package websearch

import (
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func resetPageEnv(t *testing.T) {
	t.Helper()
	if err := ConfigurePageEnv(func(string) string { return "" }, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ConfigurePageEnv(func(string) string { return "" }, "") })
}

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func refused(t *testing.T, raw string) bool {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return CurrentPagePolicy().checkURL(u) != nil
}

// An administrator's allow list can never open this host, link-local or
// cloud metadata addresses: listing them is refused by name, and even
// "everything" (0.0.0.0/0, ::/0 plus private networks) leaves them shut,
// at the link check and at the dial.
func TestAdminPageSettingsNeverOpenLinkLocalOrMetadata(t *testing.T) {
	resetPageEnv(t)
	for _, nets := range [][]string{{"169.254.169.254"}, {"169.254.0.0/16"}, {"127.0.0.0/8"}, {"::1"}, {"fe80::/10"}, {"0.0.0.0/8"}} {
		err := ValidatePageSettings(PageSettings{AllowNetworks: nets})
		if err == nil || !strings.Contains(err.Error(), "Only these networks contains") || !strings.Contains(err.Error(), "never be read") {
			t.Fatalf("%v: %v", nets, err)
		}
		if ApplyPageSettings(PageSettings{AllowNetworks: nets}) == nil {
			t.Fatalf("%v installed", nets)
		}
	}
	if err := ApplyPageSettings(PageSettings{AllowPrivate: true, AllowNetworks: []string{"0.0.0.0/0", "::/0"}}); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"http://169.254.169.254/latest/meta-data/", "http://127.0.0.1:8080/", "http://[fe80::1]/", "http://localhost/",
		"http://[::1]/", "http://0.0.0.0/"} {
		if !refused(t, raw) {
			t.Errorf("%s allowed by an admin allow-everything list", raw)
		}
	}
	p := CurrentPagePolicy()
	for _, a := range []string{"169.254.169.254", "127.0.0.1", "fe80::1"} {
		if p.addrAllowed(mustAddr(t, a)) {
			t.Errorf("dial check lets %s through", a)
		}
	}
	if refused(t, "http://10.1.2.3/") || refused(t, "https://example.com/") {
		t.Fatal("private and public addresses should be open with this list")
	}
	// Deny still wins over the admin's allow.
	if err := ApplyPageSettings(PageSettings{AllowNetworks: []string{"10.0.0.0/8"}, DenyNetworks: []string{"10.9.0.0/16"}}); err != nil {
		t.Fatal(err)
	}
	// (Names are checked against the networks at the dial, after DNS.)
	if !refused(t, "http://10.9.1.1/") || refused(t, "http://10.1.1.1/") || !refused(t, "https://93.184.215.14/") {
		t.Fatal("deny must win, and an allow list must close the public internet")
	}
}

// A JANUS_WEB_* variable set at startup wins over its field and is
// reported locked; the rest of the admin's settings still apply. An
// unchanged policy is not rebuilt.
func TestPageSettingsVariablesWinAndLock(t *testing.T) {
	env := map[string]string{"JANUS_WEB_DENY_NETWORKS": "10.9.0.0/16", "JANUS_WEB_HTTPS_ONLY": "true"}
	if err := ConfigurePageEnv(func(k string) string { return env[k] }, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ConfigurePageEnv(func(string) string { return "" }, "") })
	locks := PageLocks()
	if locks["deny_networks"] != "JANUS_WEB_DENY_NETWORKS" || locks["https_only"] != "JANUS_WEB_HTTPS_ONLY" || len(locks) != 2 {
		t.Fatalf("locks = %v", locks)
	}
	if err := ApplyPageSettings(PageSettings{AllowPrivate: true, DenyNetworks: []string{}, HTTPSOnly: false}); err != nil {
		t.Fatal(err)
	}
	p := CurrentPagePolicy()
	if !p.AllowPrivate || !p.HTTPSOnly || len(p.DenyNetworks) != 1 || p.DenyNetworks[0].String() != "10.9.0.0/16" {
		t.Fatalf("policy = %+v", p.Summary())
	}
	if err := ApplyPageSettings(PageSettings{AllowPrivate: true}); err != nil || CurrentPagePolicy() != p {
		t.Fatalf("an unchanged policy was rebuilt (%v)", err)
	}
	// A bad variable stops startup, named.
	if err := ConfigurePageEnv(func(k string) string {
		return map[string]string{"JANUS_WEB_ALLOW_NETWORKS": "nope"}[k]
	}, ""); err == nil || !strings.Contains(err.Error(), "JANUS_WEB_ALLOW_NETWORKS") {
		t.Fatalf("bad variable: %v", err)
	}
}
