package ocm

import (
	"bytes"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"fmt"
	"slices"
	"time"

	smimeasn "github.com/InfiniteLoopSpace/go_S-MIME/asn1"
	cms "github.com/InfiniteLoopSpace/go_S-MIME/cms/protocol"
	smimetsa "github.com/InfiniteLoopSpace/go_S-MIME/timestamp"
	"github.com/go-logr/logr"
	"ocm.software/ocm/api/ocm/compdesc"
	"ocm.software/ocm/api/ocm/tools/signing"
	ocmsigning "ocm.software/ocm/api/tech/signing"
	"ocm.software/ocm/api/tech/signing/signutils"
	ocmtsa "ocm.software/ocm/api/tech/signing/tsa"
)

// verifySigningTime verifies the chain of a signature that has no pinned key and returns its leaf key, so the library
// never extracts it: its tsa.Verify downloads the token's "CA Issuers" URLs before any trust check.
func verifySigningTime(
	logger logr.Logger,
	descriptor *compdesc.ComponentDescriptor,
	name string,
	issuer *pkix.Name,
	roots *x509.CertPool,
	registry ocmsigning.Registry,
) (signutils.GenericPublicKey, error) {
	if roots == nil {
		return nil, fmt.Errorf("signature %q: no root certificates to verify the signing certificate against", name)
	}

	index := descriptor.GetSignatureIndex(name)
	if index < 0 {
		return nil, fmt.Errorf("signature %q not found", name)
	}
	sig := &descriptor.Signatures[index]

	_, _, certs, err := signutils.GetSignatureFromPem([]byte(sig.Signature.Value))
	if err != nil {
		return nil, fmt.Errorf("signature %q: failed to read certificate chain: %w", name, err)
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("signature %q: no certificate chain in signature", name)
	}
	leaf, intermediates, err := signutils.GetCertificate(certs, false)
	if err != nil {
		return nil, fmt.Errorf("signature %q: failed to read signing certificate: %w", name, err)
	}
	if issuer != nil {
		if err := signutils.MatchDN(leaf.Subject, *issuer); err != nil {
			return nil, fmt.Errorf("signature %q: issuer mismatch in public key certificate: %w", name, err)
		}
	}

	var timestampErr error
	if sig.Timestamp != nil {
		genTime, err := verifyTimestamp(sig, roots, registry)
		if err == nil {
			err = signutils.VerifyCertificate(leaf, intermediates, roots, nil, &genTime)
		}
		if err == nil {
			return leaf.PublicKey, nil
		}
		timestampErr = err
	}

	now := time.Now()
	if err := signutils.VerifyCertificate(leaf, intermediates, roots, nil, &now); err != nil {
		// yes, otherwise this error is ignored in purpose
		if timestampErr != nil {
			return nil, fmt.Errorf("signature %q: timestamp not trusted (%w) and signing certificate not valid now: %w", name, timestampErr, err)
		}

		return nil, fmt.Errorf("signature %q has no timestamp and its signing certificate is not valid now: %w", name, err)
	}
	if timestampErr != nil {
		// this is a fallback behavior that is a bit lenient. we do log the error for awareness.
		logger.Info("timestamp not trusted, verified the signing certificate at the current time instead",
			"signature", name, "error", timestampErr.Error())
	}

	return leaf.PublicKey, nil
}

// verifyTimestamp checks an RFC 3161 token itself instead of using ocm's tsa.Verify, because the underlying
// go_S-MIME SignedData.Verify discards the TSA chain error and skips the signature check for RSA-PSS.
func verifyTimestamp(sig *compdesc.Signature, roots *x509.CertPool, registry ocmsigning.Registry) (time.Time, error) {
	token, err := ocmtsa.FromPem([]byte(sig.Timestamp.Value))
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid timestamp: %w", err)
	}
	info, err := smimetsa.ParseInfo(token.EncapContentInfo)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid timestamp info: %w", err)
	}
	// signutils.VerifyCertificate reads a zero time as the leaf's NotBefore, which an expired leaf passes.
	if info.GenTime.IsZero() {
		return time.Time{}, errors.New("timestamp has no generation time")
	}

	hash, digest, err := signing.DigestInfo(&signing.Options{Registry: registry}, &sig.Digest)
	if err != nil {
		return time.Time{}, fmt.Errorf("signature digest: %w", err)
	}
	expected, err := ocmtsa.NewMessageImprint(hash, digest)
	if err != nil {
		return time.Time{}, fmt.Errorf("signature digest: %w", err)
	}
	if !info.MessageImprint.HashAlgorithm.Algorithm.Equal(expected.HashAlgorithm.Algorithm) ||
		!bytes.Equal(info.MessageImprint.HashedMessage, expected.HashedMessage) {
		return time.Time{}, errors.New("timestamp does not cover the signature digest")
	}

	if len(token.SignerInfos) != 1 {
		return time.Time{}, fmt.Errorf("timestamp must have exactly one signer, got %d", len(token.SignerInfos))
	}
	certMap, err := token.X509Certificates()
	if err != nil {
		return time.Time{}, fmt.Errorf("timestamp certificates: %w", err)
	}
	certs := make([]*x509.Certificate, 0, len(certMap))
	intermediates := x509.NewCertPool()
	for _, cert := range certMap {
		certs = append(certs, cert)
		intermediates.AddCert(cert)
	}

	signer := token.SignerInfos[0]
	cert, err := signer.FindCertificate(certs)
	if err != nil {
		return time.Time{}, fmt.Errorf("timestamp signer certificate: %w", err)
	}
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   info.GenTime,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
	}); err != nil {
		return time.Time{}, fmt.Errorf("timestamp signer certificate: %w", err)
	}
	if err := verifyTimestampingEKU(cert); err != nil {
		return time.Time{}, err
	}
	if err := verifyTimestampSigner(token, signer, cert); err != nil {
		return time.Time{}, fmt.Errorf("timestamp signature: %w", err)
	}

	return info.GenTime, nil
}

var oidExtKeyUsage = asn1.ObjectIdentifier{2, 5, 29, 37}

// verifyTimestampingEKU enforces RFC 3161 2.3 like open-component-model's tsa.verifyTimestampingEKU: Go accepts
// a certificate without EKU for any usage, so timeStamping must be the only EKU and the extension critical.
func verifyTimestampingEKU(cert *x509.Certificate) error {
	if len(cert.UnknownExtKeyUsage) > 0 || !slices.Equal(cert.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping}) {
		return errors.New("timestamp signer certificate must have timeStamping as its only extended key usage")
	}
	for _, ext := range cert.Extensions {
		if ext.Id.Equal(oidExtKeyUsage) && !ext.Critical {
			return errors.New("timestamp signer certificate extended key usage extension is not marked critical")
		}
	}

	return nil
}

func verifyTimestampSigner(token *ocmtsa.TimeStamp, signer cms.SignerInfo, cert *x509.Certificate) error {
	message := token.EncapContentInfo.EContent
	if signer.SignedAttrs != nil {
		var err error
		if message, err = signedAttributes(token, signer); err != nil {
			return err
		}
	}

	algorithm, err := signer.X509SignatureAlgorithm()
	if err != nil {
		return err
	}

	return cert.CheckSignature(algorithm, message, signer.Signature)
}

// signedAttributes checks the signed attributes against the timestamp info and returns their signed encoding.
func signedAttributes(token *ocmtsa.TimeStamp, signer cms.SignerInfo) ([]byte, error) {
	hash, err := signer.Hash()
	if err != nil {
		return nil, err
	}
	if !hash.Available() {
		return nil, fmt.Errorf("unsupported digest algorithm %v", hash)
	}
	md := hash.New()
	md.Write(token.EncapContentInfo.EContent)
	attrDigest, err := signer.GetMessageDigestAttribute()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(attrDigest, md.Sum(nil)) {
		return nil, errors.New("message digest attribute does not match the timestamp info")
	}
	contentType, err := signer.GetContentTypeAttribute()
	if err != nil {
		return nil, err
	}
	if !contentType.Equal(token.EncapContentInfo.EContentType) {
		return nil, errors.New("content type attribute does not match the timestamp info")
	}

	return smimeasn.MarshalWithParams(signer.SignedAttrs, "set")
}
