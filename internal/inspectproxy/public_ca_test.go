package inspectproxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testCert struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

// makeCA mints a CA certificate; parent nil makes it self-signed.
func makeCA(t *testing.T, cn string, parent *testCert) *testCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	signer, signerKey := tmpl, key
	if parent != nil {
		tmpl.MaxPathLenZero = true
		signer, signerKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signerKey)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCert{cert: c, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadPublicCA(t *testing.T) {
	dir := t.TempDir()
	root := makeCA(t, "Test Root", nil)
	inter := makeCA(t, "Test Intermediate", root)
	other := makeCA(t, "Unrelated Root", nil)
	interPath := writeFile(t, dir, "inter.pem", inter.pem)
	rootPath := writeFile(t, dir, "root.pem", root.pem)

	t.Run("root that signs the intermediate is handed out", func(t *testing.T) {
		ca, err := LoadPublicCA(interPath, rootPath)
		if err != nil {
			t.Fatal(err)
		}
		if ca.Kind != CAKindRoot || !ca.RootSignsIntermediate || !ca.RootConfigured || len(ca.Warnings) != 0 {
			t.Fatalf("ca = %+v", ca)
		}
		if string(ca.PEM) != string(root.pem) || ca.Cert.Subject != "CN=Test Root" || ca.Intermediate.Subject != "CN=Test Intermediate" {
			t.Fatalf("handed out %s / %s", ca.Cert.Subject, ca.Intermediate.Subject)
		}
	})

	t.Run("a root that did not sign it is handed out with a warning", func(t *testing.T) {
		ca, err := LoadPublicCA(interPath, writeFile(t, dir, "other.pem", other.pem))
		if err != nil {
			t.Fatal(err)
		}
		if ca.Kind != CAKindRoot || ca.RootSignsIntermediate || len(ca.Warnings) != 1 || !strings.Contains(ca.Warnings[0], "did not sign") {
			t.Fatalf("ca = %+v", ca)
		}
	})

	t.Run("no root: the intermediate, with a warning about Node tools", func(t *testing.T) {
		ca, err := LoadPublicCA(interPath, "")
		if err != nil {
			t.Fatal(err)
		}
		if ca.Kind != CAKindIntermediate || ca.RootConfigured || len(ca.Warnings) != 1 || !strings.Contains(ca.Warnings[0], "Node tools") {
			t.Fatalf("ca = %+v", ca)
		}
		if string(ca.PEM) != string(inter.pem) {
			t.Fatal("did not hand out the intermediate")
		}
	})

	t.Run("unreadable root falls back to the intermediate", func(t *testing.T) {
		ca, err := LoadPublicCA(interPath, filepath.Join(dir, "missing.pem"))
		if err != nil {
			t.Fatal(err)
		}
		if ca.Kind != CAKindIntermediate || len(ca.Warnings) != 1 || !strings.Contains(ca.Warnings[0], "could not be read") {
			t.Fatalf("ca = %+v", ca)
		}
	})

	t.Run("root found in the CA file's own chain", func(t *testing.T) {
		chain := writeFile(t, dir, "chain.pem", append(append([]byte{}, inter.pem...), root.pem...))
		ca, err := LoadPublicCA(chain, "")
		if err != nil {
			t.Fatal(err)
		}
		if ca.Kind != CAKindRoot || !ca.RootSignsIntermediate || len(ca.Warnings) != 0 || string(ca.PEM) != string(root.pem) {
			t.Fatalf("ca = %+v", ca)
		}
	})

	t.Run("a self-signed signing CA is its own root", func(t *testing.T) {
		ca, err := LoadPublicCA(rootPath, "")
		if err != nil {
			t.Fatal(err)
		}
		if ca.Kind != CAKindRoot || len(ca.Warnings) != 0 {
			t.Fatalf("ca = %+v", ca)
		}
	})

	t.Run("an unreadable intermediate is an error", func(t *testing.T) {
		if _, err := LoadPublicCA(filepath.Join(dir, "nope.pem"), rootPath); err == nil || !strings.Contains(err.Error(), "JANUS_INSPECT_PROXY_CA_CERT") {
			t.Fatalf("err = %v", err)
		}
		if _, err := LoadPublicCA(writeFile(t, dir, "junk.pem", []byte("not a cert")), ""); err == nil {
			t.Fatal("junk accepted")
		}
	})
}

func TestFingerprintFormat(t *testing.T) {
	der := []byte("abc")
	sum := sha256.Sum256(der)
	got := Fingerprint(der)
	if len(got) != 95 || strings.ToUpper(got) != got || !strings.HasPrefix(got, "BA:78:16:BF") || sum[0] != 0xBA {
		t.Fatalf("fingerprint = %s", got)
	}
}
