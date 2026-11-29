package inspectproxy

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"sync"
	"time"
)

// leafLifetime bounds every minted host certificate. Short on purpose: a
// leaked leaf key is useful for a day at most, and leaves are re-minted
// in memory long before they expire.
const (
	leafLifetime = 24 * time.Hour
	leafRenewal  = time.Hour
	leafBackdate = 5 * time.Minute
)

// Authority mints per-host TLS certificates from the administrator's
// intermediate CA and caches them per host.
type Authority struct {
	ca     *x509.Certificate
	signer crypto.Signer
	// chain is the CA certificate followed by any further certificates
	// the CA PEM file carried; it is sent after each leaf.
	chain [][]byte
	now   func() time.Time

	mu     sync.Mutex
	leaves map[string]*tls.Certificate
}

// LoadAuthority reads the CA certificate (optionally followed by its own
// chain) and private key from PEM files.
func LoadAuthority(certPath, keyPath string) (*Authority, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("read JANUS_INSPECT_PROXY_CA_CERT: %w", err)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read JANUS_INSPECT_PROXY_CA_KEY: %w", err)
	}
	return NewAuthority(certPEM, keyPEM)
}

// NewAuthority builds an Authority from PEM bytes. The first certificate
// must be a CA allowed to sign certificates and must match the key.
func NewAuthority(certPEM, keyPEM []byte) (*Authority, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("inspect proxy CA: %w", err)
	}
	ca, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("inspect proxy CA: %w", err)
	}
	if !ca.IsCA || (ca.KeyUsage != 0 && ca.KeyUsage&x509.KeyUsageCertSign == 0) {
		return nil, errors.New("inspect proxy CA: the certificate is not a CA allowed to sign certificates")
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, errors.New("inspect proxy CA: unsupported private key type")
	}
	return &Authority{ca: ca, signer: signer, chain: pair.Certificate, now: time.Now, leaves: map[string]*tls.Certificate{}}, nil
}

// leafFor returns a certificate for host, minting (or renewing) it when
// the cache has none that is valid for at least leafRenewal more.
func (a *Authority) leafFor(host string) (*tls.Certificate, error) {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.leaves[host]; ok && c.Leaf != nil && now.Add(leafRenewal).Before(c.Leaf.NotAfter) {
		return c, nil
	}
	c, err := a.mint(host, now)
	if err != nil {
		return nil, err
	}
	a.leaves[host] = c
	return c, nil
}

func (a *Authority) mint(host string, now time.Time) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("mint leaf key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("mint leaf serial: %w", err)
	}
	notAfter := now.Add(leafLifetime)
	if notAfter.After(a.ca.NotAfter) {
		notAfter = a.ca.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: host},
		NotBefore:             now.Add(-leafBackdate),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.ca, &key.PublicKey, a.signer)
	if err != nil {
		return nil, fmt.Errorf("mint leaf for %s: %w", host, err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	chain := append([][]byte{der}, a.chain...)
	return &tls.Certificate{Certificate: chain, PrivateKey: key, Leaf: leaf}, nil
}
