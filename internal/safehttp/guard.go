package safehttp

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Outbound destinations that Janus is configured to send data to (report
// delivery webhooks) must not become a way to reach Janus's own port, the
// host's cloud metadata service or the internal network: an administrator
// approves the address, but the name can later resolve somewhere else. The
// guard therefore checks the address actually dialled, after DNS, on every
// connection.
//
//   - Always refused: loopback, link-local (169.254.0.0/16 carries cloud
//     metadata such as 169.254.169.254), multicast, unspecified, and other
//     reserved ranges.
//   - Private networks (RFC 1918, carrier-grade NAT 100.64.0.0/10, IPv6
//     unique-local) are refused unless allowPrivate returns true.

// ErrDestinationThisHost refuses this host, link-local and metadata addresses.
var ErrDestinationThisHost = errors.New("that address is this server itself, a link-local or a cloud metadata address, which Janus never sends to")

// ErrDestinationPrivate refuses private networks unless they are allowed.
var ErrDestinationPrivate = errors.New("that address is on a private network; an administrator can allow private webhook destinations in the report delivery settings")

// ErrDestinationReserved refuses addresses that are not on the internet.
var ErrDestinationReserved = errors.New("that address is reserved and not on the internet")

var guardHardPrefixes = mustPrefixes("0.0.0.0/8", "255.255.255.255/32", "fec0::/10", "192.0.0.0/24", "192.0.2.0/24",
	"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32", "64:ff9b::/96", "64:ff9b:1::/48", "2002::/16")

var guardPrivatePrefixes = mustPrefixes("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fc00::/7")

func mustPrefixes(s ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(s))
	for _, v := range s {
		out = append(out, netip.MustParsePrefix(v))
	}
	return out
}

func inPrefixes(a netip.Addr, ps []netip.Prefix) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// CheckAddr reports whether Janus may connect to a.
func CheckAddr(a netip.Addr, allowPrivate bool) error {
	a = a.Unmap()
	switch {
	case !a.IsValid() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() ||
		a.IsUnspecified() || a.IsInterfaceLocalMulticast():
		return ErrDestinationThisHost
	case inPrefixes(a, guardPrivatePrefixes):
		if allowPrivate {
			return nil
		}
		return ErrDestinationPrivate
	case inPrefixes(a, guardHardPrefixes):
		return ErrDestinationReserved
	}
	return nil
}

// CheckDestinationURL checks a destination address before it is saved or
// used: http(s) only (https unless private destinations are allowed), no
// credentials in the address, and no literal or well-known local host.
// Names are checked again, after DNS, when dialled (GuardedClient).
func CheckDestinationURL(raw string, allowPrivate bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil, errors.New("enter a full web address that starts with https://")
	}
	if u.Scheme != "https" && !(allowPrivate && u.Scheme == "http") {
		return nil, errors.New("the address must start with https://")
	}
	if u.User != nil {
		return nil, errors.New("the address must not contain a user name or password")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return nil, ErrDestinationThisHost
	}
	if a, err := netip.ParseAddr(host); err == nil {
		if err := CheckAddr(a, allowPrivate); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// GuardedClient returns a client for admin-approved destinations: every
// dialled address passes CheckAddr (allowPrivate is read per connection,
// so a settings change applies at once), environment proxies are not used
// (a proxy would dial for us and bypass the check) and redirects are
// refused. tlsConfig may be nil (Go defaults).
func GuardedClient(allowPrivate func() bool, timeout time.Duration, tlsConfig *tls.Config) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		a, err := netip.ParseAddr(host)
		if err != nil {
			return ErrDestinationReserved
		}
		return CheckAddr(a, allowPrivate != nil && allowPrivate())
	}}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	}
	return &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return ErrRedirectRefused
	}}
}
