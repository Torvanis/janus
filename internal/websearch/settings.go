package websearch

import (
	"fmt"
	"strings"
	"sync"
)

// The web page policy is the administrator's settings (Administration →
// Chat → Web pages, stored in the database and read by every replica)
// with every JANUS_WEB_* variable that was set when Janus started winning
// over its field, so an existing install keeps exactly its behavior and
// the console shows that field locked.
//
// ConfigurePageEnv runs once at startup (an invalid variable stops
// startup); ApplyPageSettings runs whenever a replica reads fresh admin
// settings and installs a new policy only when the effective rules
// changed, so a change takes effect within the settings cache's lifetime
// without a restart.

// PageSettings is the editable policy, in the same text form as the
// variables.
type PageSettings struct {
	AllowPrivate  bool
	AllowNetworks []string
	DenyNetworks  []string
	AllowDomains  []string
	DenyDomains   []string
	Ports         []string
	HTTPSOnly     bool
	// Proxy is the proxy URL in clear (the caller decrypts it).
	Proxy string
	// TLSTrust: "" (system), custom or custom-only.
	TLSTrust string
}

// PageFields maps each settings field (its JSON name in the admin API) to
// the variable that overrides it.
var PageFields = []struct{ Field, Env, Label string }{
	{"allow_private", "JANUS_WEB_ALLOW_PRIVATE", "Private networks"},
	{"allow_networks", "JANUS_WEB_ALLOW_NETWORKS", "Only these networks"},
	{"deny_networks", "JANUS_WEB_DENY_NETWORKS", "Never these networks"},
	{"allow_domains", "JANUS_WEB_ALLOW_DOMAINS", "Only these sites"},
	{"deny_domains", "JANUS_WEB_DENY_DOMAINS", "Never these sites"},
	{"ports", "JANUS_WEB_ALLOW_PORTS", "Ports"},
	{"https_only", "JANUS_WEB_HTTPS_ONLY", "HTTPS only"},
	{"proxy", "JANUS_WEB_PROXY", "Web proxy"},
	{"tls_trust", "JANUS_WEB_TLS_TRUST", "Certificates trusted"},
}

func (s PageSettings) values() map[string]string {
	b := func(v bool) string {
		if v {
			return "true"
		}
		return ""
	}
	return map[string]string{
		"JANUS_WEB_ALLOW_PRIVATE":  b(s.AllowPrivate),
		"JANUS_WEB_ALLOW_NETWORKS": strings.Join(s.AllowNetworks, ","),
		"JANUS_WEB_DENY_NETWORKS":  strings.Join(s.DenyNetworks, ","),
		"JANUS_WEB_ALLOW_DOMAINS":  strings.Join(s.AllowDomains, ","),
		"JANUS_WEB_DENY_DOMAINS":   strings.Join(s.DenyDomains, ","),
		"JANUS_WEB_ALLOW_PORTS":    strings.Join(s.Ports, ","),
		"JANUS_WEB_HTTPS_ONLY":     b(s.HTTPSOnly),
		"JANUS_WEB_PROXY":          strings.TrimSpace(s.Proxy),
		"JANUS_WEB_TLS_TRUST":      strings.TrimSpace(s.TLSTrust),
	}
}

type pageEnv struct {
	mu   sync.Mutex
	env  map[string]string // JANUS_WEB_* variables that were set (non-empty)
	ca   string            // JANUS_CA_BUNDLE
	last string            // the effective rules last installed
}

var pageState = &pageEnv{env: map[string]string{}, last: signature(nil, PageSettings{})}

func labelFor(env string) string {
	for _, f := range PageFields {
		if f.Env == env {
			return f.Label
		}
	}
	return env
}

// getter: a set variable wins (blamed by name), else the stored field
// (blamed by its label in the console).
func getter(env map[string]string, s PageSettings) func(string) (string, string) {
	vals := s.values()
	return func(key string) (string, string) {
		if v, ok := env[key]; ok {
			return v, key
		}
		return vals[key], labelFor(key)
	}
}

// signature is the effective rules as text: equal signatures, equal
// policies.
func signature(env map[string]string, s PageSettings) string {
	get := getter(env, s)
	var b strings.Builder
	for _, f := range PageFields {
		v, _ := get(f.Env)
		fmt.Fprintf(&b, "%s=%s\n", f.Env, v)
	}
	return b.String()
}

// ConfigurePageEnv records the JANUS_WEB_* variables set at startup (and
// JANUS_CA_BUNDLE) and installs the policy they give on their own. A
// mistake in a variable is returned and should stop startup.
func ConfigurePageEnv(getenv func(string) string, caBundlePath string) error {
	env := map[string]string{}
	for _, f := range PageFields {
		if v := strings.TrimSpace(getenv(f.Env)); v != "" {
			env[f.Env] = v
		}
	}
	p, err := parsePolicy(getter(env, PageSettings{}), caBundlePath)
	if err != nil {
		return err
	}
	pageState.mu.Lock()
	defer pageState.mu.Unlock()
	pageState.env, pageState.ca = env, caBundlePath
	pageState.last = signature(env, PageSettings{})
	SetPagePolicy(p)
	return nil
}

// PageLocks returns, per settings field, the variable that was set when
// Janus started and so wins over the stored value.
func PageLocks() map[string]string {
	pageState.mu.Lock()
	defer pageState.mu.Unlock()
	out := map[string]string{}
	for _, f := range PageFields {
		if _, ok := pageState.env[f.Env]; ok {
			out[f.Field] = f.Env
		}
	}
	return out
}

// ValidatePageSettings checks stored settings (merged with the variables
// as they will apply) and returns a plain error naming the field and the
// entry that is wrong.
func ValidatePageSettings(s PageSettings) error {
	pageState.mu.Lock()
	env, ca := pageState.env, pageState.ca
	pageState.mu.Unlock()
	_, err := parsePolicy(getter(env, s), ca)
	return err
}

// ApplyPageSettings installs the policy the stored settings give (with the
// variables winning) when it differs from the one in use. On a mistake the
// policy in use is kept and the error returned.
func ApplyPageSettings(s PageSettings) error {
	pageState.mu.Lock()
	defer pageState.mu.Unlock()
	sig := signature(pageState.env, s)
	if sig == pageState.last {
		return nil
	}
	p, err := parsePolicy(getter(pageState.env, s), pageState.ca)
	if err != nil {
		return err
	}
	pageState.last = sig
	old := sharedPage.Load()
	SetPagePolicy(p)
	if old != nil {
		old.client.CloseIdleConnections()
	}
	return nil
}
