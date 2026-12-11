package controller

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/Shavell/kbo/internal/gateway"
)

const (
	// certificateLifetime is how long a gateway's certificate is valid.
	certificateLifetime = 2 * 365 * 24 * time.Hour
	// certificateRenewBefore is how long before its end a certificate is
	// replaced.
	certificateRenewBefore = 30 * 24 * time.Hour
	// certificateKeepFor is how long a certificate that is due for renewal
	// must still be valid to be kept while a gateway update waits for runs
	// (storage_hold.go): the gateway that runs serves it, and clients trust
	// only the certificate in the gateway's Secret.
	certificateKeepFor = time.Hour
)

// certificateRenewal says what became of a gateway's certificate.
type certificateRenewal int

const (
	// certificateCurrent: the certificate stays, it is not due.
	certificateCurrent certificateRenewal = iota
	// certificateDeferred: the certificate is due for renewal, but stays
	// while a gateway update waits for runs.
	certificateDeferred
	// certificateReplaced: a new certificate replaced the stored one.
	certificateReplaced
)

// newCertificate returns a self-signed certificate for the DNS names and
// its key, both PEM-encoded. A gateway serves it and its clients trust
// exactly it: there is no certificate authority to protect.
func newCertificate(dnsNames []string, now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: dnsNames[0], Organization: []string{"kbo"}},
		DNSNames:              dnsNames,
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(certificateLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}

// certificateUsable reports whether a stored certificate can stay: it
// parses, covers exactly the wanted names and is valid for longer than
// renewBefore.
func certificateUsable(certPEM, keyPEM []byte, dnsNames []string, now time.Time, renewBefore time.Duration) bool {
	block, _ := pem.Decode(certPEM)
	if block == nil || len(keyPEM) == 0 {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	have, want := slices.Clone(cert.DNSNames), slices.Clone(dnsNames)
	slices.Sort(have)
	slices.Sort(want)
	return slices.Equal(have, want) && now.After(cert.NotBefore) && now.Add(renewBefore).Before(cert.NotAfter)
}

// gatewaySecretData returns the data of a gateway's Secret: what is in
// current when that is still good, new material otherwise. A certificate
// valid for renewBefore or less is replaced: certificateRenewBefore, or
// certificateKeepFor while its renewal waits for runs. The second result
// says whether anything changed.
func gatewaySecretData(current map[string][]byte, dnsNames []string, now time.Time, renewBefore time.Duration) (map[string][]byte, bool, error) {
	data := map[string][]byte{}
	changed := false

	// The token key signs every token; the reader key only read tokens
	// (it is handed to readers outside the operator, see readAccess).
	for _, name := range []string{SecretKeyTokenKey, SecretKeyReaderTokenKey} {
		if key := current[name]; len(key) >= gateway.KeySize {
			data[name] = key
			continue
		}
		key, err := gateway.NewKey()
		if err != nil {
			return nil, false, fmt.Errorf("generate %s: %w", name, err)
		}
		data[name] = key
		changed = true
	}

	if certificateUsable(current[SecretKeyTLSCert], current[SecretKeyTLSKey], dnsNames, now, renewBefore) {
		data[SecretKeyTLSCert], data[SecretKeyTLSKey] = current[SecretKeyTLSCert], current[SecretKeyTLSKey]
	} else {
		cert, key, err := newCertificate(dnsNames, now)
		if err != nil {
			return nil, false, fmt.Errorf("generate certificate: %w", err)
		}
		data[SecretKeyTLSCert], data[SecretKeyTLSKey] = cert, key
		changed = true
	}
	return data, changed, nil
}
