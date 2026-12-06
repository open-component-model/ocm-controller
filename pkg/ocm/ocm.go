package ocm

import (
	"bytes"
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/Masterminds/semver/v3"
	"github.com/go-logr/logr"
	"github.com/mandelsoft/vfs/pkg/memoryfs"
	"github.com/mandelsoft/vfs/pkg/vfs"
	"github.com/mitchellh/hashstructure/v2"
	"go.podman.io/image/v5/pkg/compression"
	"helm.sh/helm/v3/pkg/registry"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"ocm.software/ocm/api/credentials/extensions/repositories/dockerconfig"
	"ocm.software/ocm/api/ocm"
	ocmmetav1 "ocm.software/ocm/api/ocm/compdesc/meta/v1"
	"ocm.software/ocm/api/ocm/extensions/attrs/signingattr"
	"ocm.software/ocm/api/ocm/extensions/download"
	"ocm.software/ocm/api/ocm/extensions/repositories/ocireg"
	"ocm.software/ocm/api/ocm/resolvers"
	"ocm.software/ocm/api/ocm/resourcerefs"
	"ocm.software/ocm/api/ocm/tools/signing"
	"ocm.software/ocm/api/ocm/tools/transfer"
	"ocm.software/ocm/api/ocm/tools/transfer/transferhandler/standard"
	"ocm.software/ocm/api/tech/signing/signutils"
	"ocm.software/ocm/api/utils/iotools"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/open-component-model/ocm-controller/api/v1alpha1"
	"github.com/open-component-model/ocm-controller/pkg/cache"
	"github.com/open-component-model/ocm-controller/pkg/component"
)

const dockerConfigKey = ".dockerconfigjson"

// Contract defines a subset of capabilities from the OCM library.
type Contract interface {
	CreateAuthenticatedOCMContext(ctx context.Context, obj *v1alpha1.ComponentVersion) (ocm.Context, error)
	GetResource(
		ctx context.Context,
		octx ocm.Context,
		cv *v1alpha1.ComponentVersion,
		resource *v1alpha1.ResourceReference,
	) (io.ReadCloser, string, int64, error)
	GetComponentVersion(
		ctx context.Context,
		octx ocm.Context,
		repositoryURL, name, version string,
	) (ocm.ComponentVersionAccess, error)
	GetLatestValidComponentVersion(
		ctx context.Context,
		octx ocm.Context,
		obj *v1alpha1.ComponentVersion,
	) (string, ocm.ComponentVersionAccess, error)
	ListComponentVersions(ctx context.Context, logger logr.Logger, octx ocm.Context, obj *v1alpha1.ComponentVersion) ([]Version, error)
	TransferComponent(
		octx ocm.Context,
		obj *v1alpha1.ComponentVersion,
		sourceComponentVersion ocm.ComponentVersionAccess,
	) error
}

// Client implements the OCM fetcher interface.
type Client struct {
	client client.Client
	cache  cache.Cache
	// rootCertsPath, when set, is a path to a PEM bundle of trusted root
	// certificates (signing root CA + TSA root CA). It is supplied to signature
	// verification so that signatures carrying an embedded certificate chain
	// (and any RFC 3161 TSA timestamp) can be validated against these roots.
	rootCertsPath string
}

var _ Contract = &Client{}

// ClientOption configures optional Client behavior.
type ClientOption func(*Client)

// WithRootCertsFile sets the path to a PEM bundle of trusted root certificates
// used during signature verification (for PEM certificate-chain / TSA
// signatures). An empty path disables root-certificate verification.
func WithRootCertsFile(path string) ClientOption {
	return func(c *Client) {
		c.rootCertsPath = path
	}
}

// NewClient creates a new fetcher Client using the provided k8s client.
func NewClient(client client.Client, cache cache.Cache, opts ...ClientOption) *Client {
	c := &Client{
		client: client,
		cache:  cache,
	}
	for _, opt := range opts {
		opt(c)
	}

	return c
}

func (c *Client) CreateAuthenticatedOCMContext(ctx context.Context, obj *v1alpha1.ComponentVersion) (ocm.Context, error) {
	octx := ocm.New()

	if obj.Spec.ServiceAccountName != "" {
		if err := c.configureServiceAccountAccess(ctx, octx, obj.Spec.ServiceAccountName, obj.Namespace); err != nil {
			return nil, fmt.Errorf("failed to configure service account access: %w", err)
		}
	}

	if err := c.configureAccessCredentials(ctx, octx, obj.Spec.Repository, obj.Namespace); err != nil {
		return nil, fmt.Errorf("failed to configure credentials for source: %w", err)
	}

	return octx, nil
}

// configureAccessCredentials configures access credentials if needed for a source/destination repository.
func (c *Client) configureAccessCredentials(
	ctx context.Context,
	ocmCtx ocm.Context,
	repository v1alpha1.Repository,
	namespace string,
) error {
	// If there are no credentials, this call is a no-op.
	if repository.SecretRef == nil {
		return nil
	}

	logger := log.FromContext(ctx)

	if err := ConfigureCredentials(ctx, ocmCtx, c.client, repository.URL, repository.SecretRef.Name, namespace); err != nil {
		logger.V(v1alpha1.LevelDebug).Error(err, "failed to find credentials")

		// we don't ignore not found errors
		return fmt.Errorf("failed to configure credentials for component: %w", err)
	}

	logger.V(v1alpha1.LevelDebug).Info("credentials configured")

	return nil
}

func (c *Client) configureServiceAccountAccess(
	ctx context.Context,
	octx ocm.Context,
	serviceAccountName, namespace string,
) error {
	logger := log.FromContext(ctx)

	logger.V(v1alpha1.LevelDebug).Info("configuring service account credentials")
	account := &corev1.ServiceAccount{}
	if err := c.client.Get(ctx, types.NamespacedName{
		Name:      serviceAccountName,
		Namespace: namespace,
	}, account); err != nil {
		return fmt.Errorf("failed to fetch service account: %w", err)
	}

	logger.V(v1alpha1.LevelDebug).Info("got service account", "name", account.GetName())

	for _, imagePullSecret := range account.ImagePullSecrets {
		secret := &corev1.Secret{}

		if err := c.client.Get(ctx, types.NamespacedName{
			Name:      imagePullSecret.Name,
			Namespace: namespace,
		}, secret); err != nil {
			return fmt.Errorf("failed to get image pull secret: %w", err)
		}

		data, ok := secret.Data[dockerConfigKey]
		if !ok {
			return fmt.Errorf("failed to find .dockerconfigjson in secret %s", secret.Name)
		}

		repository := dockerconfig.NewRepositorySpecForConfig(data, true)

		if _, err := octx.CredentialsContext().RepositoryForSpec(repository); err != nil {
			return fmt.Errorf("failed to configure credentials for repository: %w", err)
		}
	}

	return nil
}

// GetResource returns a reader for the resource data. It is the responsibility of the caller to close the reader.
func (c *Client) GetResource(
	ctx context.Context,
	octx ocm.Context,
	cv *v1alpha1.ComponentVersion,
	resource *v1alpha1.ResourceReference,
) (io.ReadCloser, string, int64, error) {
	cd, err := component.GetComponentDescriptor(ctx, c.client, resource.ReferencePath, cv.Status.ComponentDescriptor)
	if err != nil {
		return nil, "", -1, fmt.Errorf("failed to find component descriptor for reference: %w", err)
	}

	if cd == nil {
		return nil, "", -1, fmt.Errorf(
			"component descriptor not found for reference path: %+v",
			resource.ReferencePath,
		)
	}

	// we default to the latest component version that this resource belongs to if we don't have any versions for the resource.
	version := cd.Spec.Version
	if resource.ElementMeta.Version != "" {
		version = resource.ElementMeta.Version
	}

	identity := ocmmetav1.Identity{
		v1alpha1.ComponentNameKey:    cd.Name,
		v1alpha1.ComponentVersionKey: cd.Spec.Version,
		v1alpha1.ResourceNameKey:     resource.ElementMeta.Name,
		v1alpha1.ResourceVersionKey:  version,
	}

	// Add extra identity.
	maps.Copy(identity, resource.ElementMeta.ExtraIdentity)
	if len(resource.ReferencePath) > 0 {
		var builder strings.Builder
		for _, path := range resource.ReferencePath {
			builder.WriteString(path.String())
			builder.WriteByte(':')
		}

		identity[v1alpha1.ResourceRefPath] = builder.String()
	}

	name, err := ConstructRepositoryName(identity)
	if err != nil {
		return nil, "", -1, fmt.Errorf("failed to construct name: %w", err)
	}

	cached, err := c.cache.IsCached(ctx, name, version)
	if err != nil {
		return nil, "", -1, fmt.Errorf("failed to check cache: %w", err)
	}
	if cached {
		return c.cache.FetchDataByIdentity(ctx, name, version)
	}

	cva, err := c.GetComponentVersion(ctx, octx, cv.GetRepositoryURL(), cv.Spec.Component, cv.Status.ReconciledVersion)
	if err != nil {
		return nil, "", -1, fmt.Errorf("failed to get component Version: %w", err)
	}
	defer func() {
		if cerr := cva.Close(); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()

	var identities []ocmmetav1.Identity
	identities = append(identities, resource.ReferencePath...)

	var extras []string
	for k, v := range resource.ExtraIdentity {
		extras = append(extras, k, v)
	}

	// NewIdentity creates name based identity, and extra identity is added as a key value pair.
	res, resolvedCV, err := resourcerefs.ResolveResourceReference(
		cva,
		ocmmetav1.NewNestedResourceRef(ocmmetav1.NewIdentity(resource.Name, extras...), identities),
		cva.Repository(),
	)
	if err != nil {
		return nil, "", -1, fmt.Errorf(
			"failed to resolve reference path to resource: %s %w",
			resource.Name,
			err,
		)
	}
	defer resolvedCV.Close()

	reader, mediaType, err := c.fetchResourceReader(res, cva)
	if err != nil {
		return nil, "", -1, fmt.Errorf("failed to fetch reader for resource: %w", err)
	}
	defer func() {
		if cerr := reader.Close(); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()

	decompressedReader, _, err := compression.AutoDecompress(reader)
	if err != nil {
		return nil, "", -1, fmt.Errorf("failed to autodecompress content: %w", err)
	}
	defer func() {
		if cerr := decompressedReader.Close(); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()

	// We need to push the media type... And construct the right layers I guess.
	digest, size, err := c.cache.PushData(ctx, decompressedReader, mediaType, name, version)
	if err != nil {
		return nil, "", -1, fmt.Errorf("failed to cache blob: %w", err)
	}

	// re-fetch the resource to have a streamed reader available
	dataReader, err := c.cache.FetchDataByDigest(ctx, name, digest)
	if err != nil {
		return nil, "", -1, fmt.Errorf("failed to fetch resource: %w", err)
	}

	return dataReader, digest, size, nil
}

// GetComponentVersion returns a component Version. It's the caller's responsibility to clean it up and close the component Version once done with it.
func (c *Client) GetComponentVersion(
	_ context.Context,
	octx ocm.Context,
	repositoryURL, name, version string,
) (ocm.ComponentVersionAccess, error) {
	repoSpec := ocireg.NewRepositorySpec(repositoryURL, nil)
	if repoSpec == nil {
		return nil, fmt.Errorf("failed to construct repository spec for url: %s", repositoryURL)
	}

	repo, err := octx.RepositoryForSpec(repoSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to get repository for spec: %w", err)
	}
	defer repo.Close()

	cv, err := repo.LookupComponentVersion(name, version)
	if err != nil {
		return nil, fmt.Errorf("failed to look up component Version: %w", err)
	}

	return cv, nil
}

type signatureVerificationGroup struct {
	digest     ocmmetav1.DigestSpec
	signatures []v1alpha1.Signature
}

func requiredSignatureGroups(obj *v1alpha1.ComponentVersion, cv ocm.ComponentVersionAccess) ([]signatureVerificationGroup, error) {
	descriptor := cv.GetDescriptor()
	var groups []signatureVerificationGroup
	groupIndices := make(map[ocmmetav1.DigestSpec]int)

	// fail fast on a missing signature, before loading keys or verifying digests
	for _, signature := range obj.Spec.Verify {
		index := descriptor.GetSignatureIndex(signature.Name)
		if index < 0 {
			return nil, fmt.Errorf(
				"signature with name '%s' not found in the list of provided ocm signatures",
				signature.Name,
			)
		}
		digest := descriptor.Signatures[index].Digest
		groupIndex, found := groupIndices[digest]
		if found {
			for _, existing := range groups[groupIndex].signatures {
				if existing.Name == signature.Name {
					found = false

					break
				}
			}
		}
		if !found {
			groupIndex = len(groups)
			groupIndices[digest] = groupIndex
			groups = append(groups, signatureVerificationGroup{digest: digest})
		}
		groups[groupIndex].signatures = append(groups[groupIndex].signatures, signature)
	}

	return groups, nil
}

// verifyComponent checks the required signatures. Signature names are validated before loadPublicKeys is called,
// so a missing signature is reported without a key lookup. The caller supplies the loader so the keys can be shared
// across the candidate versions of a single selection.
func (c *Client) verifyComponent(
	ctx context.Context,
	obj *v1alpha1.ComponentVersion,
	cv ocm.ComponentVersionAccess,
	loadPublicKeys func() (map[v1alpha1.Signature][]byte, error),
) error {
	groups, err := requiredSignatureGroups(obj, cv)
	if err != nil {
		return err
	}

	publicKeys, err := loadPublicKeys()
	if err != nil {
		return err
	}

	logger := log.FromContext(ctx)
	resolver := resolvers.NewCompoundResolver(cv.Repository())

	// Load the trusted root certificates once per call (not per signature
	// group). When configured, the same pool anchors both the signing-cert
	// chain and the TSA token chain for every group below.
	var (
		rootCertsOption signing.Option
		rootPool        *x509.CertPool
	)
	if c.rootCertsPath != "" {
		pem, err := os.ReadFile(c.rootCertsPath)
		if err != nil {
			return fmt.Errorf("failed to read root certificates file %q: %w", c.rootCertsPath, err)
		}
		rootPool, err = signutils.GetCertPool(pem, false)
		if err != nil {
			return fmt.Errorf("failed to build root certificate pool from %q: %w", c.rootCertsPath, err)
		}
		rootCertsOption = signing.RootCertificates(rootPool)
	}

	for _, group := range groups {
		value := group.digest.Value
		if value == "" {
			return fmt.Errorf("signature '%s' has no digest to verify against", group.signatures[0].Name)
		}

		options := []signing.Option{signing.Resolver(resolver), signing.VerifyDigests()}
		if rootCertsOption != nil {
			options = append(options, rootCertsOption)
		}
		for _, signature := range group.signatures {
			signatureOptions, err := verifySignatureOptions(signature, publicKeys)
			if err != nil {
				return err
			}
			options = append(options, signatureOptions...)
		}

		opts := signing.NewOptions(options...)
		get := signingattr.Get(cv.GetContext())
		if err := opts.Complete(get); err != nil {
			return fmt.Errorf("failed to complete signature check: %w", err)
		}

		dig, err := signing.ApplyWithContext(ctx, nil, cv, opts)
		if err != nil {
			return fmt.Errorf("failed to apply signing while verifying component: %w", err)
		}

		if dig.Value != value {
			return fmt.Errorf("%s signature did not match key value", group.signatures[0].Name)
		}

		if err := verifyKeyOptionalSigningTimes(logger, cv, group.signatures, publicKeys, rootPool, opts); err != nil {
			return err
		}

		for _, signature := range group.signatures {
			logger.Info("component verified", "signature", signature.Name)
		}
	}

	return nil
}

func (c *Client) signaturePublicKeys(ctx context.Context, obj *v1alpha1.ComponentVersion) (map[v1alpha1.Signature][]byte, error) {
	keys := make(map[v1alpha1.Signature][]byte)
	secrets := make(map[string]*corev1.Secret)

	for _, signature := range obj.Spec.Verify {
		if signature.PublicKey.Value != "" {
			cert, err := signature.PublicKey.DecodePublicValue()
			if err != nil {
				return nil, fmt.Errorf("failed to get public key for verification: %w", err)
			}
			keys[signature] = cert

			continue
		}

		// No inline value and no secret reference means the public key is not
		// pinned for this signature. In that case verification relies on the
		// certificate chain embedded in the signature (and any RFC 3161 TSA
		// timestamp) being validated against the configured root certificates.
		// That key-optional path must be opted into EXPLICITLY by providing an
		// (optionally empty) issuers list, so a simply-incomplete config is not
		// silently treated as keyless. nil issuers (field omitted) + no key is a
		// configuration error; an empty issuers list ([]) is a valid opt-in.
		if signature.PublicKey.SecretRef == nil {
			if c.rootCertsPath == "" {
				return nil, errors.New("no public key provided and no signing root certificates configured")
			}

			if signature.Issuers == nil {
				return nil, fmt.Errorf(
					"verify entry %q: must set publicKey.value, publicKey.secretRef, or issuers (an empty issuers list opts in to TSA/embedded-chain verification)",
					signature.Name,
				)
			}
			// Opted in to key-optional verification: record no key so
			// opts.PublicKey(name) stays nil and the library extracts/validates
			// the key from the embedded certificate chain. Any issuer DN
			// constraints are wired separately in verifyComponent.
			if _, err := parseIssuer(signature); err != nil {
				return nil, err
			}

			continue
		}

		name := signature.PublicKey.SecretRef.Name
		secret, found := secrets[name]
		if !found {
			secret = &corev1.Secret{}
			if err := c.client.Get(ctx, client.ObjectKey{Namespace: obj.Namespace, Name: name}, secret); err != nil {
				return nil, fmt.Errorf("failed to get public key for verification: %w", err)
			}
			secrets[name] = secret
		}

		cert, ok := secret.Data[signature.Name]
		if !ok {
			return nil, errors.New("failed to get public key for verification: public key not found")
		}

		keys[signature] = cert
	}

	return keys, nil
}

func verifySignatureOptions(signature v1alpha1.Signature, publicKeys map[v1alpha1.Signature][]byte) ([]signing.Option, error) {
	var options []signing.Option
	// Only register a public key when one was configured. When absent,
	// omit the PublicKey option so opts.PublicKey(name) stays nil and the
	// library extracts/validates the key from the signature certificate
	// chain (and any TSA timestamp) against the configured root certs.
	if key, ok := publicKeys[signature]; ok {
		options = append(options, signing.PublicKey(signature.Name, key))
	} else if signature.Issuers != nil {
		// signing.IssuerFor drops DN parse errors and then clears the issuer check of the
		// group's first signature, so only pre-validated names reach the library.
		issuer, err := parseIssuer(signature)
		if err != nil {
			return nil, err
		}
		if issuer != nil {
			options = append(options, signing.PKIXIssuerFor(signature.Name, *issuer))
		}
	}

	return append(options, signing.VerifySignature(signature.Name)), nil
}

// parseIssuer returns the issuer DN that constrains a key-optional signature, or nil when none is set.
func parseIssuer(signature v1alpha1.Signature) (*pkix.Name, error) {
	if signature.Issuers == nil {
		return nil, nil
	}
	switch n := len(*signature.Issuers); {
	case n == 0:
		// The library then matches the subject against the signature name, and drops the check if that is no usable DN.
		if _, err := parseSubjectDN(signature.Name); err != nil {
			return nil, fmt.Errorf("verify entry %q: issuers is empty and the signature name is not a valid subject DN: %w", signature.Name, err)
		}

		return nil, nil
	case n > 1:
		return nil, fmt.Errorf("verify entry %q: at most one issuer is supported, got %d", signature.Name, n)
	}

	raw := (*signature.Issuers)[0]
	dn, err := parseSubjectDN(raw)
	if err != nil {
		return nil, fmt.Errorf("verify entry %q: invalid issuer %q: %w", signature.Name, raw, err)
	}

	return dn, nil
}

func parseSubjectDN(raw string) (*pkix.Name, error) {
	dn, err := signutils.ParseDN(raw)
	if err != nil {
		return nil, err
	}
	// signutils.MatchDN ignores SN, so an SN-only DN would match every certificate.
	if dn.SerialNumber != "" {
		return nil, errors.New("SN is not supported")
	}
	if dn.CommonName == "" && len(dn.Country)+len(dn.Province)+len(dn.Locality)+len(dn.PostalCode)+
		len(dn.StreetAddress)+len(dn.Organization)+len(dn.OrganizationalUnit) == 0 {
		return nil, errors.New("no attribute to match")
	}

	return dn, nil
}

// GetLatestValidComponentVersion selects the latest version matching the constraint and verification policy.
// Without verification, it returns only the version string to avoid fetching the descriptor.
// When verification is required, the caller must close the returned verified component.
func (c *Client) GetLatestValidComponentVersion(
	ctx context.Context,
	octx ocm.Context,
	obj *v1alpha1.ComponentVersion,
) (string, ocm.ComponentVersionAccess, error) {
	logger := log.FromContext(ctx)

	versions, err := c.ListComponentVersions(ctx, logger, octx, obj)
	if err != nil {
		return "", nil, fmt.Errorf("failed to get component versions: %w", err)
	}

	if len(versions) == 0 {
		return "", nil, fmt.Errorf("no versions found for component '%s'", obj.Spec.Component)
	}

	sort.SliceStable(versions, func(i, j int) bool {
		return versions[i].Semver.GreaterThan(versions[j].Semver)
	})

	constraint, err := semver.NewConstraint(obj.Spec.Version.Semver)
	if err != nil {
		return "", nil, fmt.Errorf("failed to parse constraint version: %w", err)
	}

	// load keys once per selection, after the signature-name precheck; a new selection
	// reloads and retries a previous load error
	loadPublicKeys := sync.OnceValues(func() (map[v1alpha1.Signature][]byte, error) {
		return c.signaturePublicKeys(ctx, obj)
	})

	for _, v := range versions {
		if valid, _ := constraint.Validate(v.Semver); !valid {
			continue
		}
		if len(obj.Spec.Verify) == 0 {
			return v.Version, nil, nil
		}
		cv, err := c.GetComponentVersion(ctx, octx, obj.Spec.Repository.URL, obj.Spec.Component, v.Version)
		if err != nil {
			logger.Error(err, "ignoring version as it failed verification", "version", v.Version, "component", obj.Spec.Component)

			continue
		}
		if err := c.verifyComponent(ctx, obj, cv, loadPublicKeys); err != nil {
			_ = cv.Close()
			logger.Error(err, "ignoring version as it failed verification", "version", v.Version, "component", obj.Spec.Component)

			continue
		}

		return v.Version, cv, nil
	}

	return "", nil, fmt.Errorf("no matching versions found for constraint '%s'", obj.Spec.Version.Semver)
}

// Version has two values to be able to sort a list but still return the actual Version.
// The Version might contain a `v`.
type Version struct {
	Semver  *semver.Version
	Version string
}

func (c *Client) ListComponentVersions(
	_ context.Context,
	logger logr.Logger,
	octx ocm.Context,
	obj *v1alpha1.ComponentVersion,
) ([]Version, error) {
	repoSpec := ocireg.NewRepositorySpec(obj.Spec.Repository.URL, nil)

	repo, err := octx.RepositoryForSpec(repoSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to get repository for spec: %w", err)
	}
	defer repo.Close()

	// get the component Version
	cv, err := repo.LookupComponent(obj.Spec.Component)
	if err != nil {
		return nil, fmt.Errorf("component error: %w", err)
	}
	defer cv.Close()

	versions, err := cv.ListVersions()
	if err != nil {
		return nil, fmt.Errorf("failed to list versions for component: %w", err)
	}

	var result []Version
	for _, v := range versions {
		parsed, err := semver.NewVersion(v)
		if err != nil {
			logger.Error(err, "ignoring version as it was invalid semver", "version", v)
			// ignore versions that are invalid semver.
			continue
		}
		result = append(result, Version{
			Semver:  parsed,
			Version: v,
		})
	}

	return result, nil
}

func (c *Client) TransferComponent(
	octx ocm.Context,
	obj *v1alpha1.ComponentVersion,
	sourceComponentVersion ocm.ComponentVersionAccess,
) error {
	sourceRepoSpec := ocireg.NewRepositorySpec(obj.Spec.Repository.URL, nil)
	source, err := octx.RepositoryForSpec(sourceRepoSpec)
	if err != nil {
		return fmt.Errorf("failed to get source repo: %w", err)
	}
	defer source.Close()

	targetRepoSpec := ocireg.NewRepositorySpec(obj.Spec.Destination.URL, nil)
	target, err := octx.RepositoryForSpec(targetRepoSpec)
	if err != nil {
		return fmt.Errorf("failed to get target repo: %w", err)
	}
	defer target.Close()

	handler, err := standard.New(
		standard.Recursive(true),
		standard.ResourcesByValue(true),
		standard.Overwrite(true),
		standard.Resolver(source),
		standard.Resolver(target),
	)
	if err != nil {
		return fmt.Errorf("failed to construct target handler: %w", err)
	}

	if err := transfer.TransferVersion(
		nil,
		transfer.TransportClosure{},
		sourceComponentVersion,
		target,
		handler,
	); err != nil {
		return fmt.Errorf("failed to transfer version to destination repository: %w", err)
	}

	return nil
}

// We add this decision because OCM is storing the Helm artifact as an ociArtifact at the
// time of this writing. This means, when fetching the resource via the normal route
// it will return an OCI blob instead of the actual helm chart content.
// Because of that, we need to create our own downloader when we are dealing with
// helm charts.
func (c *Client) fetchResourceReader(res ocm.ResourceAccess, cva ocm.ComponentVersionAccess) (_ io.ReadCloser, _ string, err error) {
	if res.Meta().Type == "helmChart" {
		return c.fetchHelmChartResource(res, cva, err)
	}

	// use the plain resource reader
	access, err := res.AccessMethod()
	if err != nil {
		return nil, "", fmt.Errorf("failed to fetch access spec: %w", err)
	}

	reader, err := access.Reader()
	if err != nil {
		return nil, "", fmt.Errorf("failed to fetch reader: %w", errors.Join(err, access.Close()))
	}

	// Ignore the media type as we set it to a default in OCI package
	return iotools.AddReaderCloser(reader, access), "", nil
}

func (c *Client) fetchHelmChartResource(res ocm.ResourceAccess, cva ocm.ComponentVersionAccess, err error) (io.ReadCloser, string, error) {
	vf := vfs.New(memoryfs.New())
	defer func() {
		if rerr := vf.RemoveAll("downloaded"); rerr != nil {
			// ignore not exist errors that vfs implementation can throw sometimes.
			if !errors.Is(rerr, os.ErrNotExist) {
				err = errors.Join(err, rerr)
			}
		}
	}()

	d := download.For(cva.GetContext())
	// Note that helm downloader does _NOT_ return the path element of the Downloader's output.
	_, chart, err := d.Download(nil, res, "downloaded", vf)
	if err != nil {
		return nil, "", fmt.Errorf("failed to download helm chart content: %w", err)
	}

	content, rerr := vf.ReadFile(chart)
	if rerr != nil {
		return nil, "", fmt.Errorf("failed to find the downloaded file: %w", rerr)
	}
	reader := io.NopCloser(bytes.NewBuffer(content))

	return reader, registry.ChartLayerMediaType, nil
}

// ConstructRepositoryName hashes the name and passes it back.
func ConstructRepositoryName(identity ocmmetav1.Identity) (string, error) {
	repositoryName, err := HashIdentity(identity)
	if err != nil {
		return "", fmt.Errorf("failed to create hash for identity: %w", err)
	}

	return repositoryName, nil
}

// HashIdentity returns the string hash of an ocm identity.
func HashIdentity(id ocmmetav1.Identity) (string, error) {
	hash, err := hashstructure.Hash(id, hashstructure.FormatV2, nil)
	if err != nil {
		return "", fmt.Errorf("failed to hash identity: %w", err)
	}

	return fmt.Sprintf("sha-%d", hash), nil
}
