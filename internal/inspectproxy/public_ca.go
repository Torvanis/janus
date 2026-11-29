package inspectproxy

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Kinds of certificate PublicCA hands out.
const (
	// CAKindRoot is a self-signed root: what clients should trust.
	CAKindRoot = "root"
	// CAKindIntermediate is the signing intermediate, handed out only when
	// no root is known. Node tools (Claude Code, Gemini CLI) refuse to
	// trust it on its own, because OpenSSL there needs a full chain.
	CAKindIntermediate = "intermediate"
)

// CertSummary describes one certificate in words an administrator can
// check against what they installed. SHA256 is the fingerprint of the DER
// bytes, upper-case hex pairs separated by colons (the form browsers and
// `openssl x509 -fingerprint -sha256` print).
type CertSummary struct {
	Subject   string    `json:"subject"`
	Issuer    string    `json:"issuer"`
	NotBefore time.Time `json:"not_before"`
	NotAfter  time.Time `json:"not_after"`
	SHA256    string    `json:"sha256"`
}

// PublicCA is the certificate people install so their tools accept the
// proxy's per-host certificates, plus what is known about the chain.
type PublicCA struct {
	// PEM is the certificate to hand out (root when known, else the
	// intermediate).
	PEM []byte
	// Kind is CAKindRoot or CAKindIntermediate.
	Kind string
	// Cert describes the certificate in PEM.
	Cert CertSummary
	// Intermediate describes the CA that signs the per-host certificates.
	Intermediate CertSummary
	// RootConfigured is true when JANUS_INSPECT_PROXY_CA_ROOT was set.
	RootConfigured bool
	// RootSignsIntermediate is true when the handed-out root verifiably
	// signed the intermediate (or the intermediate is itself a root).
	RootSignsIntermediate bool
	// Warnings are problems an administrator should fix; none of them
	// stop the proxy.
	Warnings []string
}

// Fingerprint returns the SHA-256 fingerprint of a DER certificate in the
// colon-separated upper-case form.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	h := strings.ToUpper(hex.EncodeToString(sum[:]))
	parts := make([]string, 0, len(sum))
	for i := 0; i < len(h); i += 2 {
		parts = append(parts, h[i:i+2])
	}
	return strings.Join(parts, ":")
}

func summarize(c *x509.Certificate) CertSummary {
	return CertSummary{
		Subject: c.Subject.String(), Issuer: c.Issuer.String(),
		NotBefore: c.NotBefore.UTC(), NotAfter: c.NotAfter.UTC(), SHA256: Fingerprint(c.Raw),
	}
}

func parseCerts(data []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("no PEM certificate found")
	}
	return out, nil
}

func selfSigned(c *x509.Certificate) bool {
	return bytes.Equal(c.RawIssuer, c.RawSubject) && c.CheckSignatureFrom(c) == nil
}

func signs(root, child *x509.Certificate) bool {
	return bytes.Equal(child.RawIssuer, root.RawSubject) && child.CheckSignatureFrom(root) == nil
}

func encodePEM(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

// LoadPublicCA reads the intermediate CA certificate (JANUS_INSPECT_PROXY_CA_CERT,
// optionally followed by its chain) and the optional root
// (JANUS_INSPECT_PROXY_CA_ROOT) and decides what to hand out. Only an
// unreadable intermediate is an error: a missing, unreadable or unrelated
// root is a warning, and the intermediate is handed out instead.
func LoadPublicCA(intermediatePath, rootPath string) (*PublicCA, error) {
	raw, err := os.ReadFile(intermediatePath)
	if err != nil {
		return nil, fmt.Errorf("read JANUS_INSPECT_PROXY_CA_CERT: %w", err)
	}
	chain, err := parseCerts(raw)
	if err != nil {
		return nil, fmt.Errorf("JANUS_INSPECT_PROXY_CA_CERT: %w", err)
	}
	inter := chain[0]
	out := &PublicCA{Intermediate: summarize(inter), RootConfigured: rootPath != ""}
	use := func(c *x509.Certificate, kind string, verified bool) *PublicCA {
		out.PEM, out.Kind, out.Cert, out.RootSignsIntermediate = encodePEM(c), kind, summarize(c), verified
		return out
	}

	if rootPath != "" {
		rootRaw, err := os.ReadFile(rootPath)
		if err != nil {
			out.Warnings = append(out.Warnings, "JANUS_INSPECT_PROXY_CA_ROOT could not be read, so the intermediate is handed out instead: "+err.Error())
		} else if roots, err := parseCerts(rootRaw); err != nil {
			out.Warnings = append(out.Warnings, "JANUS_INSPECT_PROXY_CA_ROOT holds no usable certificate, so the intermediate is handed out instead: "+err.Error())
		} else {
			root := roots[0]
			if signs(root, inter) || bytes.Equal(root.Raw, inter.Raw) {
				return use(root, CAKindRoot, true), nil
			}
			// Hand out what the administrator chose, but say plainly that
			// tools trusting it will refuse the proxy's certificates.
			out.Warnings = append(out.Warnings, "The JANUS_INSPECT_PROXY_CA_ROOT certificate did not sign the intermediate in JANUS_INSPECT_PROXY_CA_CERT. Tools that trust it will refuse the proxy's certificates.")
			return use(root, CAKindRoot, false), nil
		}
	}

	if selfSigned(inter) {
		// The signing CA is itself a root: hand it out as one.
		return use(inter, CAKindRoot, true), nil
	}
	// The CA file may carry its own chain up to the root.
	for _, c := range chain[1:] {
		if selfSigned(c) && signs(c, inter) {
			return use(c, CAKindRoot, true), nil
		}
	}
	if rootPath == "" {
		out.Warnings = append(out.Warnings, "JANUS_INSPECT_PROXY_CA_ROOT is not set, so the intermediate is handed out. Node tools such as Claude Code and Gemini CLI need the root: set JANUS_INSPECT_PROXY_CA_ROOT to the root certificate.")
	}
	return use(inter, CAKindIntermediate, false), nil
}
