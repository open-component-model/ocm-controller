package ocm

import (
	"crypto"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	smimeasn "github.com/InfiniteLoopSpace/go_S-MIME/asn1"
	cms "github.com/InfiniteLoopSpace/go_S-MIME/cms/protocol"
	"github.com/InfiniteLoopSpace/go_S-MIME/oid"
	smimetsa "github.com/InfiniteLoopSpace/go_S-MIME/timestamp"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ocmmetav1 "ocm.software/ocm/api/ocm/compdesc/meta/v1"
	"ocm.software/ocm/api/ocm/extensions/attrs/signingattr"
	"ocm.software/ocm/api/ocm/resolvers"
	"ocm.software/ocm/api/ocm/tools/signing"
	ocmsigning "ocm.software/ocm/api/tech/signing"
	"ocm.software/ocm/api/tech/signing/handlers/rsa"
	"ocm.software/ocm/api/tech/signing/signutils"
	ocmtsa "ocm.software/ocm/api/tech/signing/tsa"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/open-component-model/ocm-controller/api/v1alpha1"
	fakeocm "github.com/open-component-model/ocm-controller/pkg/fakes"
)

type testCA struct {
	cert *x509.Certificate
	key  signutils.GenericPrivateKey
	// caIssuers is the "CA Issuers" URL list of the TSA certificates this CA issues.
	caIssuers []string
}

func newTestCA(t *testing.T, cn string, notBefore time.Time) testCA {
	t.Helper()
	key, _, err := rsa.CreateKeyPair()
	require.NoError(t, err)
	cert, _, err := signutils.CreateCertificate(&signutils.Specification{
		Subject:      pkix.Name{CommonName: cn},
		IsCA:         true,
		CAPrivateKey: key,
		NotBefore:    &notBefore,
		Validity:     10 * 365 * 24 * time.Hour,
	})
	require.NoError(t, err)

	return testCA{cert: cert, key: key}
}

// issue returns a leaf certificate, its PEM chain (leaf first) and its private key.
func (ca testCA) issue(
	t *testing.T, subject pkix.Name, notBefore time.Time, validity time.Duration, extKeyUsages ...x509.ExtKeyUsage,
) (*x509.Certificate, []byte, signutils.GenericPrivateKey) {
	t.Helper()
	usages := signutils.Usages{x509.KeyUsageDigitalSignature}
	for _, usage := range extKeyUsages {
		usages = append(usages, usage)
	}
	key, pub, err := rsa.CreateKeyPair()
	require.NoError(t, err)
	cert, chain, err := signutils.CreateCertificate(&signutils.Specification{
		Subject:      subject,
		PublicKey:    pub,
		CAPrivateKey: ca.key,
		CAChain:      ca.cert,
		RootCAs:      ca.cert,
		NotBefore:    &notBefore,
		Validity:     validity,
		Usages:       usages,
	})
	require.NoError(t, err)

	return cert, chain, key
}

var (
	oidExtKeyUsageExt  = asn1.ObjectIdentifier{2, 5, 29, 37}
	oidKPCodeSigning   = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 3}
	oidKPTimeStamping  = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 8}
	oidKPUnknownForTSA = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 99999, 2}
)

// issueTSA returns a TSA certificate with the given EKU OIDs. signutils cannot mark the EKU extension critical.
func (ca testCA) issueTSA(t *testing.T, notBefore time.Time, critical bool, ekus ...asn1.ObjectIdentifier) (*x509.Certificate, signutils.GenericPrivateKey) {
	t.Helper()
	key, pub, err := rsa.CreateKeyPair()
	require.NoError(t, err)
	ekuValue, err := asn1.Marshal(ekus)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "tsa"},
		NotBefore:             notBefore,
		NotAfter:              notBefore.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IssuingCertificateURL: ca.caIssuers,
		ExtraExtensions:       []pkix.Extension{{Id: oidExtKeyUsageExt, Critical: critical, Value: ekuValue}},
	}
	caSigner, ok := ca.key.(crypto.Signer)
	require.True(t, ok)
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, pub, caSigner)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return cert, key
}

func writeRoots(t *testing.T, roots ...*x509.Certificate) string {
	t.Helper()
	var data []byte
	for _, root := range roots {
		data = append(data, signutils.CertificateToPem(root)...)
	}
	path := filepath.Join(t.TempDir(), "roots.pem")
	require.NoError(t, os.WriteFile(path, data, 0o600))

	return path
}

// signWithChain adds a signature that embeds the signing certificate chain, as `ocm sign` does with --cert.
func signWithChain(t *testing.T, comp *fakeocm.Component, name string, key signutils.GenericPrivateKey, chain []byte, root *x509.Certificate) {
	t.Helper()
	certs, err := signutils.GetCertificateChain(chain, false)
	require.NoError(t, err)
	opts := signing.NewOptions(
		signing.Sign(ocmsigning.DefaultHandlerRegistry().GetSigner(rsa.Algorithm), name),
		signing.PKIXIssuerFor(name, certs[0].Subject),
		signing.Resolver(resolvers.NewCompoundResolver(comp.Repository())),
		signing.PrivateKey(name, key),
		signing.PublicKey(name, chain),
		signing.RootCertificates(root),
		signing.Update(),
		signing.VerifyDigests(),
	)
	require.NoError(t, opts.Complete(signingattr.Get(comp.GetContext())))
	_, err = signing.Apply(nil, nil, comp, opts)
	require.NoError(t, err)
}

// attachTimestamp builds an RFC 3161 token for the named signature's digest, signed by tsaCert.
func attachTimestamp(
	t *testing.T, comp *fakeocm.Component, name string, digestValue string,
	tsaCert *x509.Certificate, tsaKey signutils.GenericPrivateKey, genTime time.Time, signers int,
) {
	t.Helper()
	digest, err := hex.DecodeString(digestValue)
	require.NoError(t, err)
	imprint, err := ocmtsa.NewMessageImprint(crypto.SHA256, digest)
	require.NoError(t, err)
	content, err := smimeasn.Marshal(smimetsa.TSTInfo{
		Version:        1,
		Policy:         asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 99999, 1},
		MessageImprint: *imprint,
		SerialNumber:   big.NewInt(1),
		GenTime:        genTime.UTC().Truncate(time.Second),
	})
	require.NoError(t, err)
	token, err := cms.NewSignedData(cms.EncapsulatedContentInfo{EContentType: oid.TSTInfo, EContent: content})
	require.NoError(t, err)
	signer, ok := tsaKey.(crypto.Signer)
	require.True(t, ok)
	for range signers {
		require.NoError(t, token.AddSignerInfo(tls.Certificate{Certificate: [][]byte{tsaCert.Raw}, PrivateKey: signer, Leaf: tsaCert}, nil))
	}
	data, err := ocmtsa.ToPem(token)
	require.NoError(t, err)

	descriptor := comp.GetDescriptor()
	index := descriptor.GetSignatureIndex(name)
	require.GreaterOrEqual(t, index, 0)
	descriptor.Signatures[index].Timestamp = &ocmmetav1.TimestampSpec{Value: string(data)}
}

func keyOptionalComponentVersion(component string, verify ...v1alpha1.Signature) *v1alpha1.ComponentVersion {
	return &v1alpha1.ComponentVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "test-name", Namespace: "default"},
		Spec: v1alpha1.ComponentVersionSpec{
			Component:  component,
			Version:    v1alpha1.Version{Semver: "v0.0.1"},
			Repository: v1alpha1.Repository{URL: "localhost"},
			Verify:     verify,
		},
	}
}

func issuers(dns ...string) *[]string {
	return &dns
}

func TestClient_VerifyComponentKeyOptionalCertChain(t *testing.T) {
	const component = "ocm.software/key-optional"
	now := time.Now()
	signingCA := newTestCA(t, "signing-root", now.Add(-72*time.Hour))
	tsaCA := newTestCA(t, "tsa-root", now.Add(-72*time.Hour))
	rogueTSACA := newTestCA(t, "rogue-tsa-root", now.Add(-72*time.Hour))
	otherCA := newTestCA(t, "other-root", now.Add(-72*time.Hour))
	tsaFrom := now.Add(-72 * time.Hour)
	tsaCert, tsaKey := tsaCA.issueTSA(t, tsaFrom, true, oidKPTimeStamping)
	rogueTSACert, rogueTSAKey := rogueTSACA.issueTSA(t, tsaFrom, true, oidKPTimeStamping)
	extraEKUCert, extraEKUKey := tsaCA.issueTSA(t, tsaFrom, true, oidKPTimeStamping, oidKPCodeSigning)
	unknownEKUCert, unknownEKUKey := tsaCA.issueTSA(t, tsaFrom, true, oidKPTimeStamping, oidKPUnknownForTSA)
	nonCriticalCert, nonCriticalKey := tsaCA.issueTSA(t, tsaFrom, false, oidKPTimeStamping)

	type timestamp struct {
		cert    *x509.Certificate
		key     signutils.GenericPrivateKey
		genTime time.Time
		digest  string
		// self signs the token with the signing leaf itself.
		self    bool
		signers int
	}
	expiredAt := now.Add(-48 * time.Hour)
	for _, tt := range []struct {
		name      string
		ca        testCA
		sigName   string
		subject   pkix.Name
		noEKU     bool
		notBefore time.Time
		issuers   *[]string
		timestamp *timestamp
		wantErr   string
		wantLog   string
	}{
		{
			name:    "valid chain without timestamp, default subject match on the signature name",
			ca:      signingCA,
			subject: pkix.Name{CommonName: Signature},
			issuers: issuers(),
		},
		{
			name:    "configured issuer matches",
			ca:      signingCA,
			subject: pkix.Name{CommonName: "signer", Organization: []string{"acme"}},
			issuers: issuers("CN=signer,O=acme"),
		},
		{
			name:    "configured issuer mismatch",
			ca:      signingCA,
			subject: pkix.Name{CommonName: "signer"},
			issuers: issuers("CN=someone-else"),
			wantErr: "issuer mismatch",
		},
		{
			name:    "empty issuers still requires the signature name as subject",
			ca:      signingCA,
			subject: pkix.Name{CommonName: "signer"},
			issuers: issuers(),
			wantErr: "issuer mismatch",
		},
		{
			name:    "empty issuers with a signature name that is no DN",
			ca:      signingCA,
			sigName: "team=release",
			subject: pkix.Name{CommonName: "attacker"},
			issuers: issuers(),
			wantErr: "signature name is not a valid subject DN",
		},
		{
			name:    "empty issuers with an SN-only signature name",
			ca:      signingCA,
			sigName: "SN=1",
			subject: pkix.Name{CommonName: "attacker"},
			issuers: issuers(),
			wantErr: "signature name is not a valid subject DN",
		},
		{
			name:    "empty issuers with a DN signature name still matches the subject",
			ca:      signingCA,
			sigName: "O=acme",
			subject: pkix.Name{CommonName: "attacker"},
			issuers: issuers(),
			wantErr: "issuer mismatch",
		},
		{
			name:    "chain from an untrusted root",
			ca:      otherCA,
			subject: pkix.Name{CommonName: Signature},
			issuers: issuers(),
			wantErr: "unknown authority",
		},
		{
			name:      "expired chain without timestamp",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			notBefore: expiredAt,
			issuers:   issuers(),
			wantErr:   "has no timestamp and its signing certificate is not valid now",
		},
		{
			name:      "expired chain with a trusted timestamp inside its validity",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			notBefore: expiredAt,
			issuers:   issuers(),
			timestamp: &timestamp{cert: tsaCert, key: tsaKey, genTime: expiredAt.Add(time.Hour)},
		},
		{
			name:      "expired chain with a timestamp from an untrusted TSA",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			notBefore: expiredAt,
			issuers:   issuers(),
			timestamp: &timestamp{cert: rogueTSACert, key: rogueTSAKey, genTime: expiredAt.Add(time.Hour)},
			wantErr:   "timestamp not trusted",
		},
		{
			name:      "expired chain with a timestamp over another digest",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			notBefore: expiredAt,
			issuers:   issuers(),
			timestamp: &timestamp{
				cert: tsaCert, key: tsaKey, genTime: expiredAt.Add(time.Hour),
				digest: "0000000000000000000000000000000000000000000000000000000000000000",
			},
			wantErr: "timestamp does not cover the signature digest",
		},
		{
			name:      "expired chain without EKU timestamped by its own key",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			noEKU:     true,
			notBefore: expiredAt,
			issuers:   issuers(),
			timestamp: &timestamp{self: true, genTime: expiredAt.Add(time.Hour)},
			wantErr:   "must have timeStamping as its only extended key usage",
		},
		{
			name:      "expired chain with a TSA certificate that has an extra EKU",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			notBefore: expiredAt,
			issuers:   issuers(),
			timestamp: &timestamp{cert: extraEKUCert, key: extraEKUKey, genTime: expiredAt.Add(time.Hour)},
			wantErr:   "must have timeStamping as its only extended key usage",
		},
		{
			name:      "expired chain with a TSA certificate that has an unknown extra EKU",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			notBefore: expiredAt,
			issuers:   issuers(),
			timestamp: &timestamp{cert: unknownEKUCert, key: unknownEKUKey, genTime: expiredAt.Add(time.Hour)},
			wantErr:   "must have timeStamping as its only extended key usage",
		},
		{
			name:      "expired chain with a TSA certificate whose EKU is not critical",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			notBefore: expiredAt,
			issuers:   issuers(),
			timestamp: &timestamp{cert: nonCriticalCert, key: nonCriticalKey, genTime: expiredAt.Add(time.Hour)},
			wantErr:   "extended key usage extension is not marked critical",
		},
		{
			name:      "expired chain with a timestamp that has two signers",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			notBefore: expiredAt,
			issuers:   issuers(),
			timestamp: &timestamp{cert: tsaCert, key: tsaKey, genTime: expiredAt.Add(time.Hour), signers: 2},
			wantErr:   "timestamp must have exactly one signer, got 2",
		},
		{
			name:      "valid chain with an untrusted timestamp falls back to the current time",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			issuers:   issuers(),
			timestamp: &timestamp{cert: rogueTSACert, key: rogueTSAKey, genTime: now.Add(-time.Hour)},
			wantLog:   "unknown authority",
		},
		{
			name:      "expired chain with a trusted timestamp that has a zero generation time",
			ca:        signingCA,
			subject:   pkix.Name{CommonName: Signature},
			notBefore: expiredAt.Add(-24 * time.Hour),
			issuers:   issuers(),
			timestamp: &timestamp{cert: tsaCert, key: tsaKey},
			wantErr:   "timestamp has no generation time",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			notBefore := tt.notBefore
			if notBefore.IsZero() {
				notBefore = now.Add(-time.Hour)
			}
			sigName := tt.sigName
			if sigName == "" {
				sigName = Signature
			}
			var extKeyUsages []x509.ExtKeyUsage
			if !tt.noEKU {
				extKeyUsages = append(extKeyUsages, x509.ExtKeyUsageCodeSigning)
			}
			leaf, chain, key := tt.ca.issue(t, tt.subject, notBefore, 24*time.Hour, extKeyUsages...)

			octx := fakeocm.NewFakeOCMContext()
			comp := &fakeocm.Component{Name: component, Version: "v0.0.1"}
			require.NoError(t, octx.AddComponent(comp))
			signWithChain(t, comp, sigName, key, chain, tt.ca.cert)
			if ts := tt.timestamp; ts != nil {
				digest := ts.digest
				if digest == "" {
					digest = comp.GetDescriptor().Signatures[0].Digest.Value
				}
				tsCert, tsKey := ts.cert, ts.key
				if ts.self {
					tsCert, tsKey = leaf, key
				}
				signers := ts.signers
				if signers == 0 {
					signers = 1
				}
				attachTimestamp(t, comp, sigName, digest, tsCert, tsKey, ts.genTime, signers)
			}

			client := NewClient(env.FakeKubeClient(), nil, WithRootCertsFile(writeRoots(t, signingCA.cert, tsaCA.cert)))
			cv := keyOptionalComponentVersion(component, v1alpha1.Signature{Name: sigName, Issuers: tt.issuers})
			var fallbackLogs []string
			ctx := log.IntoContext(t.Context(), funcr.New(func(_, args string) {
				if strings.Contains(args, "timestamp not trusted") {
					fallbackLogs = append(fallbackLogs, args)
				}
			}, funcr.Options{}))
			err := client.verifyComponent(ctx, cv, comp, directKeyLoader(client, ctx, cv))
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			if tt.wantLog == "" {
				require.Empty(t, fallbackLogs)
			} else {
				require.Len(t, fallbackLogs, 1)
				require.Contains(t, fallbackLogs[0], `"signature"="`+sigName+`"`)
				require.Contains(t, fallbackLogs[0], tt.wantLog)
			}
		})
	}
}

// The library's tsa.Verify downloads the "CA Issuers" URLs of the token's certificates before any trust check.
func TestClient_VerifyComponentKeyOptionalDoesNotFetchCAIssuers(t *testing.T) {
	const component = "ocm.software/key-optional-ca-issuers"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()

	now := time.Now()
	signingCA := newTestCA(t, "signing-root", now.Add(-72*time.Hour))
	tsaCA := newTestCA(t, "tsa-root", now.Add(-72*time.Hour))
	selfMadeCA := newTestCA(t, "self-made-root", now.Add(-72*time.Hour))
	tsaCA.caIssuers = []string{server.URL}
	selfMadeCA.caIssuers = []string{server.URL}

	for _, tt := range []struct {
		name      string
		signingCA testCA
		tsaCA     testCA
		wantErr   string
	}{
		{name: "trusted chain and timestamp", signingCA: signingCA, tsaCA: tsaCA},
		{name: "self-made chain and timestamp", signingCA: selfMadeCA, tsaCA: selfMadeCA, wantErr: "unknown authority"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requests.Store(0)
			_, chain, key := tt.signingCA.issue(t, pkix.Name{CommonName: Signature}, now.Add(-time.Hour), 24*time.Hour, x509.ExtKeyUsageCodeSigning)
			tsaCert, tsaKey := tt.tsaCA.issueTSA(t, now.Add(-72*time.Hour), true, oidKPTimeStamping)
			require.Equal(t, []string{server.URL}, tsaCert.IssuingCertificateURL)

			octx := fakeocm.NewFakeOCMContext()
			comp := &fakeocm.Component{Name: component, Version: "v0.0.1"}
			require.NoError(t, octx.AddComponent(comp))
			signWithChain(t, comp, Signature, key, chain, tt.signingCA.cert)
			attachTimestamp(t, comp, Signature, comp.GetDescriptor().Signatures[0].Digest.Value, tsaCert, tsaKey, now.Add(-time.Minute), 1)

			client := NewClient(env.FakeKubeClient(), nil, WithRootCertsFile(writeRoots(t, signingCA.cert, tsaCA.cert)))
			cv := keyOptionalComponentVersion(component, v1alpha1.Signature{Name: Signature, Issuers: issuers()})
			err := client.verifyComponent(t.Context(), cv, comp, directKeyLoader(client, t.Context(), cv))
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			require.Zero(t, requests.Load())
		})
	}
}

// A malformed issuer on one signature used to clear the issuer check of the first signature in its group.
func TestClient_VerifyComponentMalformedIssuerInGroup(t *testing.T) {
	const component = "ocm.software/key-optional-group"
	now := time.Now()
	ca := newTestCA(t, "signing-root", now.Add(-72*time.Hour))
	_, chainA, keyA := ca.issue(t, pkix.Name{CommonName: "alice"}, now.Add(-time.Hour), 24*time.Hour, x509.ExtKeyUsageCodeSigning)
	_, chainB, keyB := ca.issue(t, pkix.Name{CommonName: "b"}, now.Add(-time.Hour), 24*time.Hour, x509.ExtKeyUsageCodeSigning)

	octx := fakeocm.NewFakeOCMContext()
	comp := &fakeocm.Component{Name: component, Version: "v0.0.1"}
	require.NoError(t, octx.AddComponent(comp))
	signWithChain(t, comp, "a", keyA, chainA, ca.cert)
	signWithChain(t, comp, "b", keyB, chainB, ca.cert)
	require.Equal(t, comp.GetDescriptor().Signatures[0].Digest, comp.GetDescriptor().Signatures[1].Digest)

	client := NewClient(env.FakeKubeClient(), nil, WithRootCertsFile(writeRoots(t, ca.cert)))
	verify := func(issuerB string) error {
		cv := keyOptionalComponentVersion(component,
			v1alpha1.Signature{Name: "a", Issuers: issuers("CN=mallory")},
			v1alpha1.Signature{Name: "b", Issuers: issuers(issuerB)},
		)

		return client.verifyComponent(t.Context(), cv, comp, directKeyLoader(client, t.Context(), cv))
	}

	require.ErrorContains(t, verify("CN=b"), "issuer mismatch")
	require.ErrorContains(t, verify("CN=b,DC=acme"), `invalid issuer "CN=b,DC=acme"`)
}

func TestClient_SignaturePublicKeysValidatesIssuers(t *testing.T) {
	client := NewClient(env.FakeKubeClient(), nil, WithRootCertsFile("/etc/ocm/trust/roots.pem"))
	for _, tt := range []struct {
		name    string
		sigName string
		issuers *[]string
		wantErr string
	}{
		{name: "empty list", issuers: issuers()},
		{name: "empty list with a DN signature name", sigName: "O=acme", issuers: issuers()},
		{name: "empty list with a signature name that is no DN", sigName: "team=release", issuers: issuers(), wantErr: "not a valid subject DN"},
		{name: "empty list with an SN-only signature name", sigName: "SN=1", issuers: issuers(), wantErr: "SN is not supported"},
		{name: "common name", issuers: issuers("signer")},
		{name: "full DN", issuers: issuers("CN=signer,O=acme,C=DE")},
		{name: "empty string", issuers: issuers(""), wantErr: `invalid issuer ""`},
		{name: "blank string", issuers: issuers("  "), wantErr: `invalid issuer "  "`},
		{name: "unsupported attribute", issuers: issuers("CN=someone-else,DC=acme,DC=com"), wantErr: "invalid issuer"},
		{name: "serial number only", issuers: issuers("SN=1234"), wantErr: "SN is not supported"},
		{name: "serial number with common name", issuers: issuers("CN=signer,SN=1234"), wantErr: "SN is not supported"},
		{name: "two entries", issuers: issuers("someone-else", ""), wantErr: "at most one issuer is supported, got 2"},
		{name: "two valid entries", issuers: issuers("CN=a", "CN=b"), wantErr: "at most one issuer is supported, got 2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sigName := tt.sigName
			if sigName == "" {
				sigName = "sig"
			}
			obj := keyOptionalComponentVersion("ocm.software/issuers", v1alpha1.Signature{Name: sigName, Issuers: tt.issuers})
			keys, err := client.signaturePublicKeys(t.Context(), obj)
			if tt.wantErr == "" {
				require.NoError(t, err)
				require.Empty(t, keys)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}
