package config

import (
	"slices"
	"strings"
	"testing"
)

func TestInspectProxyConfig(t *testing.T) {
	reset := func(t *testing.T) {
		setBaseline(t)
		setDevAuth(t)
		for _, k := range []string{"JANUS_INSPECT_PROXY_ADDR", "JANUS_INSPECT_PROXY_CA_CERT", "JANUS_INSPECT_PROXY_CA_KEY", "JANUS_INSPECT_PROXY_UNKNOWN_HOSTS", "JANUS_INSPECT_PROXY_FAIL_MODE", "JANUS_INSPECT_PROXY_CA_ROOT", "JANUS_INSPECT_PROXY_PUBLIC_ADDR"} {
			t.Setenv(k, "")
		}
	}

	t.Run("off by default with the default host list", func(t *testing.T) {
		reset(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.InspectProxyAddr != "" || c.InspectProxyUnknownHosts != "tunnel" {
			t.Fatalf("addr=%q unknown=%q", c.InspectProxyAddr, c.InspectProxyUnknownHosts)
		}
		for _, h := range DefaultInspectProxyHosts {
			if !slices.Contains(c.InspectProxyHosts, h) {
				t.Fatalf("default host %s missing from %v", h, c.InspectProxyHosts)
			}
		}
	})

	t.Run("on without a CA is refused", func(t *testing.T) {
		reset(t)
		t.Setenv("JANUS_INSPECT_PROXY_ADDR", ":3128")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "JANUS_INSPECT_PROXY_CA_CERT") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("explicit hosts, deny and CA", func(t *testing.T) {
		reset(t)
		t.Setenv("JANUS_INSPECT_PROXY_ADDR", ":3128")
		t.Setenv("JANUS_INSPECT_PROXY_CA_CERT", "/ca.pem")
		t.Setenv("JANUS_INSPECT_PROXY_CA_KEY", "/ca.key")
		t.Setenv("JANUS_INSPECT_PROXY_HOSTS", "API.Anthropic.com, *.example.com")
		t.Setenv("JANUS_INSPECT_PROXY_UNKNOWN_HOSTS", "deny")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.InspectProxyHosts, []string{"*.example.com", "api.anthropic.com"}) || c.InspectProxyUnknownHosts != "deny" {
			t.Fatalf("hosts=%v unknown=%q", c.InspectProxyHosts, c.InspectProxyUnknownHosts)
		}
	})

	t.Run("bad values are refused by name", func(t *testing.T) {
		reset(t)
		t.Setenv("JANUS_INSPECT_PROXY_UNKNOWN_HOSTS", "allow")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "JANUS_INSPECT_PROXY_UNKNOWN_HOSTS") {
			t.Fatalf("err = %v", err)
		}
		t.Setenv("JANUS_INSPECT_PROXY_UNKNOWN_HOSTS", "")
		t.Setenv("JANUS_INSPECT_PROXY_HOSTS", "https://api.openai.com/")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "JANUS_INSPECT_PROXY_HOSTS") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("fail mode defaults to closed and accepts open", func(t *testing.T) {
		reset(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.InspectProxyFailMode != "closed" {
			t.Fatalf("default fail mode = %q, want closed", c.InspectProxyFailMode)
		}
		t.Setenv("JANUS_INSPECT_PROXY_FAIL_MODE", " Open ")
		if c, err = Load(); err != nil || c.InspectProxyFailMode != "open" {
			t.Fatalf("fail mode = %q, err = %v", c.InspectProxyFailMode, err)
		}
		t.Setenv("JANUS_INSPECT_PROXY_FAIL_MODE", "ignore")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "JANUS_INSPECT_PROXY_FAIL_MODE") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("public address defaults to the public URL host and the listen port", func(t *testing.T) {
		reset(t)
		t.Setenv("JANUS_PUBLIC_URL", "http://127.0.0.1:8080")
		t.Setenv("JANUS_INSPECT_PROXY_ADDR", ":3129")
		t.Setenv("JANUS_INSPECT_PROXY_CA_CERT", "/ca.pem")
		t.Setenv("JANUS_INSPECT_PROXY_CA_KEY", "/ca.key")
		t.Setenv("JANUS_INSPECT_PROXY_CA_ROOT", " /root.pem ")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.InspectProxyPublicAddr != "127.0.0.1:3129" || c.InspectProxyCARoot != "/root.pem" {
			t.Fatalf("public=%q root=%q", c.InspectProxyPublicAddr, c.InspectProxyCARoot)
		}
	})

	t.Run("explicit public address, and a bad one is refused by name", func(t *testing.T) {
		reset(t)
		t.Setenv("JANUS_INSPECT_PROXY_ADDR", ":3128")
		t.Setenv("JANUS_INSPECT_PROXY_CA_CERT", "/ca.pem")
		t.Setenv("JANUS_INSPECT_PROXY_CA_KEY", "/ca.key")
		t.Setenv("JANUS_INSPECT_PROXY_PUBLIC_ADDR", "janus-proxy.example.com:8443")
		c, err := Load()
		if err != nil || c.InspectProxyPublicAddr != "janus-proxy.example.com:8443" {
			t.Fatalf("public=%q err=%v", c.InspectProxyPublicAddr, err)
		}
		for _, bad := range []string{"janus-proxy.example.com", "http://janus-proxy.example.com:3128", ":3128"} {
			t.Setenv("JANUS_INSPECT_PROXY_PUBLIC_ADDR", bad)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "JANUS_INSPECT_PROXY_PUBLIC_ADDR") {
				t.Fatalf("%q: err = %v", bad, err)
			}
		}
	})
}
