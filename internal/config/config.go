// Package config loads and validates all runtime configuration from environment
// variables. Nothing below this package may call os.Getenv: configuration is read
// once at startup, validated, and passed explicitly.
package config

import (
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/fipsmode"
	"github.com/torvanis/janus/internal/revocation"
	"github.com/torvanis/janus/internal/truststore"
)

// DefaultDatabaseURL is the embedded-SQLite database used when
// JANUS_DATABASE_URL is unset: a zero-configuration, single-node evaluation
// mode. Production deployments set an explicit postgres:// URL.
const DefaultDatabaseURL = "sqlite:///data/janus.db"

// DefaultBuildVersion is the version used when JANUS_BUILD_VERSION is unset.
// Release builds set it with the Go linker -X flag.
var DefaultBuildVersion = "dev"

// DefaultBuildSHA is the revision used when JANUS_BUILD_SHA is unset.
var DefaultBuildSHA = "unknown"

// DefaultBuildDate is the release date used when JANUS_BUILD_DATE is unset.
// Release builds set YYYY-MM-DD for perpetual-license maintenance checks.
var DefaultBuildDate = ""

// STIGMinAuditRetentionDays is the audit retention floor and default of the
// STIG profile (JANUS_STIG_PROFILE): 30 months.
const STIGMinAuditRetentionDays = 913

// Config is the fully validated runtime configuration for the gateway.
type Config struct {
	// Server
	ListenAddr string
	// MetricsAddr is where Prometheus metrics are served, on a listener of
	// their own so the public port never exposes them. "off" disables it.
	MetricsAddr string
	// ContentSecurityPolicy is how the console's resource policy is sent:
	// "enforce", "report-only" (the browser reports what it would refuse
	// and refuses nothing) or "off". JANUS_CONTENT_SECURITY_POLICY.
	ContentSecurityPolicy string
	PublicURL             string
	TLSCertPath           string
	TLSKeyPath            string
	// TLSSelfSigned (JANUS_TLS_SELF_SIGNED) serves TLS with a self-signed
	// certificate Janus generates and keeps (encrypted) in the database:
	// a stopgap until an issued certificate is mounted. Its names come from
	// JANUS_TLS_SELF_SIGNED_NAMES (default: the public URL's host,
	// localhost, 127.0.0.1); lifetime JANUS_TLS_SELF_SIGNED_DAYS (1–1095,
	// default 365).
	TLSSelfSigned      bool
	TLSSelfSignedNames []string
	TLSSelfSignedDays  int
	// TLSRequire (JANUS_TLS_REQUIRE) refuses to start unless Janus serves
	// TLS itself (JANUS_TLS_CERT_PATH or JANUS_TLS_SELF_SIGNED): the hop
	// from a proxy to Janus is then encrypted too.
	TLSRequire   bool
	LogLevel     string
	Environment  string
	BuildVersion string
	BuildSHA     string
	// BuildDate (YYYY-MM-DD) is the release date; perpetual keys are checked
	// against it before migrations run. Empty for dev builds (never refuses).
	BuildDate string
	// LicenseFile is an optional path to a JANUS-LICENSE-1 key file; when set
	// and present it takes precedence over a key installed via Admin → System.
	LicenseFile string
	// LicenseSync nil leaves UI/database opt-in authoritative (default off).
	// An explicitly supplied boolean pins runtime state, including false.
	LicenseSync         *bool
	LicenseSyncToken    string `json:"-"`
	LicenseSyncTokenSet bool
	// UpdateCheck enables the daily, opt-in version check against
	// janusedge.com. Forced off by Offline.
	UpdateCheck bool
	// Offline asserts an air-gapped deployment: no update check, ever.
	Offline bool
	// Price catalog refresh (internal/pricecatalog). PriceCatalogRefresh is
	// JANUS_PRICE_CATALOG_REFRESH (daily|off): nil when unset, so the
	// Admin setting decides; when set it wins and the UI shows it locked.
	PriceCatalogRefresh *bool
	// PriceCatalogURL is JANUS_PRICE_CATALOG_URL; when set it wins over the
	// Admin setting. Under JANUS_OFFLINE the refresh runs only when this is
	// set (a catalog the site hosts itself).
	PriceCatalogURL string
	// PriceCatalogSignatureOff is JANUS_PRICE_CATALOG_REQUIRE_SIGNATURE=false
	// (the signature is required by default, and the zero Config requires
	// it). Environment only: it lets an offline site serve a copy it edited
	// or did not sign.
	PriceCatalogSignatureOff bool
	// PriceCatalogKeys is JANUS_PRICE_CATALOG_KEYS: extra trusted Ed25519
	// public keys (base64, comma-separated), e.g. an internal provider's.
	PriceCatalogKeys []string
	// STIGProfile is JANUS_STIG_PROFILE: the STIG configuration profile
	// (internal/stigprofile). Load applies its defaults; stigprofile.Check
	// refuses the settings it does not allow.
	STIGProfile bool
	// TLSRevocation is JANUS_TLS_REVOCATION: revocation checking (OCSP,
	// then CRL) of every outbound TLS server certificate. off (default),
	// soft or hard; the STIG profile defaults it to hard and refuses off.
	TLSRevocation string
	// TLSRevocationExplicit records that JANUS_TLS_REVOCATION was set.
	TLSRevocationExplicit bool
	// OCSPResponder (JANUS_OCSP_RESPONDER) overrides the OCSP responder URL
	// in certificates, for an enclave's local responder.
	OCSPResponder string
	// UpdateCheckRequested and OfflineDisabled record an explicit
	// JANUS_UPDATE_CHECK=true / JANUS_OFFLINE=false, which the STIG profile
	// refuses rather than silently overriding.
	UpdateCheckRequested bool
	OfflineDisabled      bool

	// Storage
	DatabaseURL string
	// DatabaseURLDefaulted is true when JANUS_DATABASE_URL was unset and the
	// embedded-SQLite default was applied. main logs a prominent warning in
	// that case; an explicitly configured URL — even a sqlite one — does not
	// trigger it.
	DatabaseURLDefaulted bool

	// Crypto
	EncryptionKey []byte

	// Identity
	OIDCProviderURL  string
	OIDCClientID     string
	OIDCClientSecret string
	OIDCScopes       []string
	OIDCEmailClaim   string
	OIDCNameClaim    string
	OIDCGroupsClaim  string
	// DevAuthEnabled turns on a local username/password-free login used for
	// evaluation deployments where no IdP exists yet. Never enable in production.
	DevAuthEnabled bool

	BootstrapAdminEmails []string
	// AdminGroups lists IdP group names (normalized to lowercase) whose
	// members are promoted to admin on sign-in, mirroring the promote-only
	// semantics of BootstrapAdminEmails. Optional: empty means group-based
	// admin promotion is inert.
	AdminGroups []string

	// LocalOnly puts the gateway in local-only mode (JANUS_LOCAL_ONLY) for
	// self-hosted deployments with no billing relationship: cost computation
	// is skipped (usage events record zero cost), USD-based quotas become
	// inert and can no longer be created, and every cost/spend/pricing
	// surface is hidden in the UI. Token, request, and latency accounting is
	// unaffected. Default false: behavior is identical to a billed deployment.
	LocalOnly bool
	// ChatAutoTitle (JANUS_CHAT_AUTO_TITLE, default true) names a chat with a
	// short model-written title after its first reply; the call is metered
	// like the chat and shows in the request log as janus-chat-title.
	ChatAutoTitle bool

	// PerformanceMode (JANUS_PERFORMANCE_MODE, Business edition) batches
	// usage writes and commits them without waiting for the WAL flush. It
	// trades a bounded metering-loss window for throughput; see
	// httpapi/performance_mode.go. Default false.
	PerformanceMode bool
	// DBMaxConns caps this process's PostgreSQL pool (JANUS_DB_MAX_CONNS,
	// default 25). Keep replicas x DBMaxConns under the server's
	// max_connections with headroom for admin tools and the operator.
	DBMaxConns int
	// DBConnectTimeout bounds each new PostgreSQL connection attempt, TLS
	// and startup included (JANUS_DB_CONNECT_TIMEOUT, default 5s, 1s-2m).
	// Without it a connection opened toward a primary that just vanished
	// waits for the kernel's SYN retries (about 2 minutes) and every
	// replica fails /readyz meanwhile. A connect_timeout in
	// JANUS_DATABASE_URL (or PGCONNECT_TIMEOUT) takes precedence.
	DBConnectTimeout time.Duration

	// ShutdownDelay is how long the process keeps serving after SIGTERM with
	// /readyz already answering 503, before it closes the listener
	// (JANUS_SHUTDOWN_DELAY, default 0 = close at once). On Kubernetes it
	// covers the time endpoint removal takes to reach the ingress and
	// kube-proxy, so no request lands on a closed port.
	ShutdownDelay time.Duration
	// ShutdownGrace is how long in-flight requests, streams included, may
	// take to finish once the listener is closed (JANUS_SHUTDOWN_GRACE,
	// default 30s). The usage-writer drain that follows gets at least 5s
	// more, so terminationGracePeriodSeconds must cover
	// ShutdownDelay + ShutdownGrace + 5s plus a margin.
	ShutdownGrace time.Duration

	// Sessions
	SessionTTL         time.Duration
	SessionIdleTimeout time.Duration
	CookieSecure       bool

	// Proxy behavior
	TrustedProxies []*net.IPNet
	// UpstreamConnTimeout, UpstreamTTFBTimeout and UpstreamTotalTimeout are
	// the per-hop upstream timeouts as loaded from the environment
	// (JANUS_UPSTREAM_*_TIMEOUT_SECONDS). They are the DEFAULTS only: an
	// administrator may override any of them at runtime through
	// PATCH /api/v1/admin/system/upstream-timeouts, and the override is
	// persisted in the database so it survives restarts and applies on every
	// replica. The proxy therefore never reads these fields directly; it goes
	// through UpstreamTimeoutDefaults() merged with the stored overrides
	// (httpapi.Server.effectiveUpstreamTimeouts).
	UpstreamConnTimeout  time.Duration
	UpstreamTTFBTimeout  time.Duration
	UpstreamTotalTimeout time.Duration
	MaxResponseBytes     int64
	CABundlePath         string
	// ConfigCacheTTL bounds how stale the proxy hot path may see slow-changing
	// configuration (models, grants, rules, flags) on replicas other than the
	// one that processed an admin write. Users must see a
	// model enable/disable within 5 seconds, so the default is 5s and raising
	// it above 5 trades that contract for fewer database reads.
	ConfigCacheTTL time.Duration
	// CABundle is the trust store for every outbound TLS call (upstream
	// proxying, model discovery, alert webhooks, OIDC). It is the system pool
	// extended with the PEM certificates from JANUS_CA_BUNDLE, and nil when
	// the variable is unset (default verification applies).
	CABundle *x509.CertPool
	// CADir (JANUS_CA_DIR) is a directory of PEM certificates added to the
	// trust store, typically Kubernetes ConfigMaps mounted by the chart.
	CADir string
	// TrustDoDRoots (JANUS_TRUST_DOD_ROOTS) adds the embedded DoD PKI
	// root CAs to the trust store. Default: on in the FIPS edition.
	TrustDoDRoots bool

	// Jobs
	DiscoveryInterval    time.Duration
	UsageRetentionDays   int
	AuditRetentionDays   int
	PurgeJobTimeUTC      string
	QuotaCheckpointEvery time.Duration
	// ReportRunTimeout (JANUS_REPORT_RUN_TIMEOUT, default 10m) is the most
	// time one report run may take before it fails with "timeout".
	ReportRunTimeout time.Duration
	// ReportWorkers (JANUS_REPORT_WORKERS, default 1) is how many report
	// runs this process executes at once. 0 means this process never runs
	// reports (a separate reports Deployment does).
	ReportWorkers int
	// ReportExportTTL (JANUS_REPORT_EXPORT_TTL, default 720h = 30 days) is
	// how long a saved report export is kept; never longer than its run.
	ReportExportTTL time.Duration
	// ReportMaxConcurrent (JANUS_REPORT_MAX_CONCURRENT, default 2) caps the
	// report runs executing at once across every replica. Set the same value
	// on every replica.
	ReportMaxConcurrent int
	// ReportScheduleSlots (JANUS_REPORT_SCHEDULE_SLOTS, default 1) is how many
	// of those slots prefer scheduled runs; at least one slot always stays
	// for interactive runs.
	ReportScheduleSlots int
	// ReportExecutor (JANUS_REPORT_EXECUTOR, default "planner") picks how
	// report runs execute: "planner" runs them as resumable time-window
	// chunks with progress and an ETA; "single" runs each as one query
	// (the pre-chunking behaviour, kept for rollback).
	ReportExecutor string

	// Troubleshooting mode (JANUS_TROUBLESHOOT_DIR). When set, an
	// administrator may choose the "disk" storage backend for captured
	// request/response bodies, which are then written as files under this
	// directory instead of into the database. Empty (the default) leaves
	// only the database backend available. Whatever the backend, capture
	// only happens while an administrator has explicitly enabled a
	// troubleshooting session; there is no always-on mode, because every
	// captured body is payload data the gateway otherwise never retains,
	// and a permanently-on session costs a buffered copy of every matching
	// response plus the storage the retention policy allows.
	TroubleshootDir string

	// File storage (chat attachments, troubleshooting capture bodies).
	// StorageMode is JANUS_STORAGE_MODE ("database" or "s3"); empty leaves
	// the choice to the admin UI (Settings → General → File storage), and
	// a non-empty value makes every storage field read-only there.
	StorageMode string
	S3Endpoint  string
	// ChatSearchSearXNGURL (JANUS_CHAT_SEARCH_SEARXNG_URL) is a SearXNG
	// instance run next to this deployment. Janus turns Chat web search on with it at
	// startup, once; an administrator's later changes stick.
	ChatSearchSearXNGURL string
	S3Bucket             string
	S3Region             string
	S3PathStyle          bool
	S3Prefix             string
	S3AccessKeyID        string
	S3SecretAccessKey    string `json:"-"`
	// S3CAFile is a PEM file of extra CAs for the S3 endpoint
	// (JANUS_S3_CA_FILE); S3CABundle holds its contents once loaded.
	S3CAFile   string
	S3CABundle string `json:"-"`
	// StorageMaxObjectBytes caps one stored file
	// (JANUS_STORAGE_MAX_OBJECT_BYTES, default 25 MiB).
	StorageMaxObjectBytes int64
	// ChatMaxUploadBytes caps one Janus Chat attachment
	// (JANUS_CHAT_MAX_UPLOAD_BYTES, default 20 MiB). The effective limit is
	// the smaller of this and StorageMaxObjectBytes.
	ChatMaxUploadBytes int64

	// Inspecting forward proxy (internal/inspectproxy). InspectProxyAddr
	// (JANUS_INSPECT_PROXY_ADDR) is the CONNECT listener; empty leaves the
	// proxy off. InspectProxyCACert / InspectProxyCAKey
	// (JANUS_INSPECT_PROXY_CA_CERT / _CA_KEY) are PEM files of the
	// intermediate CA that signs the per-host certificates; both are
	// required when the proxy is on. InspectProxyHosts
	// (JANUS_INSPECT_PROXY_HOSTS) are the hosts whose traffic is decrypted
	// and observed; every other host is tunnelled blind or refused, per
	// InspectProxyUnknownHosts (JANUS_INSPECT_PROXY_UNKNOWN_HOSTS: tunnel
	// or deny). InspectProxyFailMode (JANUS_INSPECT_PROXY_FAIL_MODE: closed,
	// the default, or open) decides a request whose policy check failed or
	// timed out: closed blocks it, open forwards it (recorded as an error).
	// InspectProxyCARoot (JANUS_INSPECT_PROXY_CA_ROOT, optional) is the PEM
	// of the root CA that signed the intermediate: the certificate people
	// install, handed out at /inspect-proxy/ca.pem. Node tools need the
	// root, not the intermediate. InspectProxyPublicAddr
	// (JANUS_INSPECT_PROXY_PUBLIC_ADDR) is the host:port people put in
	// HTTPS_PROXY; by default the host of JANUS_PUBLIC_URL with the port
	// of InspectProxyAddr.
	InspectProxyFailMode     string
	InspectProxyAddr         string
	InspectProxyCACert       string
	InspectProxyCAKey        string
	InspectProxyCARoot       string
	InspectProxyPublicAddr   string
	InspectProxyHosts        []string
	InspectProxyUnknownHosts string

	// Notifications
	SMTPHost string
	SMTPPort int
	SMTPUser string
	SMTPPass string
	SMTPFrom string

	// Telemetry. OTELEndpoint empty means OTLP export is off and
	// Prometheus remains the only telemetry surface.
	OTELEndpoint       string
	OTELExportInterval time.Duration
}

// UpstreamTimeouts is one complete set of per-hop upstream timeouts: how long
// the gateway waits to establish a connection, to receive the first response
// byte (response headers) after sending the request, and for the whole
// exchange. A zero value for any hop means "unbounded" for that hop, which the
// test harness relies on; Load never produces zero because envSeconds rejects
// non-positive values.
type UpstreamTimeouts struct {
	Connect time.Duration
	TTFB    time.Duration
	Total   time.Duration
}

// MaxUpstreamTimeout is the largest value an administrator may set for any
// upstream timeout at runtime (24 hours). It exists to catch a mistyped
// value — 300000 instead of 300 — before it silently disables a safeguard,
// not to express any real operational limit.
const MaxUpstreamTimeout = 24 * time.Hour

// UpstreamTimeoutDefaults returns the environment-derived timeout set. These
// are the values in force until an administrator overrides them at runtime.
func (c *Config) UpstreamTimeoutDefaults() UpstreamTimeouts {
	return UpstreamTimeouts{Connect: c.UpstreamConnTimeout, TTFB: c.UpstreamTTFBTimeout, Total: c.UpstreamTotalTimeout}
}

// WithOverrides returns a copy of t where every positive override replaces
// the corresponding default. Overrides are expressed in whole seconds, the
// unit administrators see; zero (or negative) means "keep the default".
func (t UpstreamTimeouts) WithOverrides(connectSeconds, ttfbSeconds, totalSeconds int) UpstreamTimeouts {
	out := t
	if connectSeconds > 0 {
		out.Connect = time.Duration(connectSeconds) * time.Second
	}
	if ttfbSeconds > 0 {
		out.TTFB = time.Duration(ttfbSeconds) * time.Second
	}
	if totalSeconds > 0 {
		out.Total = time.Duration(totalSeconds) * time.Second
	}
	return out
}

// Validate reports whether the set is internally consistent: a first-byte or
// connect bound longer than the total bound can never fire, so accepting one
// would let an administrator believe they raised a limit that the total still
// cuts. Zero (unbounded) hops are skipped.
func (t UpstreamTimeouts) Validate() error {
	if t.Total > 0 && t.TTFB > t.Total {
		return fmt.Errorf("the time-to-first-byte timeout (%ds) must not exceed the total timeout (%ds)", int(t.TTFB.Seconds()), int(t.Total.Seconds()))
	}
	if t.Total > 0 && t.Connect > t.Total {
		return fmt.Errorf("the connect timeout (%ds) must not exceed the total timeout (%ds)", int(t.Connect.Seconds()), int(t.Total.Seconds()))
	}
	return nil
}

// Redacted returns a copy of the config safe to log or expose in admin status
// output: every secret is replaced with a presence indicator.
func (c *Config) Redacted() map[string]any {
	return map[string]any{
		"listen_addr":                c.ListenAddr,
		"metrics_addr":               c.MetricsAddr,
		"content_security_policy":    c.ContentSecurityPolicy,
		"public_url":                 c.PublicURL,
		"environment":                c.Environment,
		"log_level":                  c.LogLevel,
		"database":                   scheme(c.DatabaseURL),
		"oidc_provider_url":          c.OIDCProviderURL,
		"oidc_client_id":             c.OIDCClientID,
		"oidc_secret_configured":     c.OIDCClientSecret != "",
		"dev_auth_enabled":           c.DevAuth(),
		"local_only":                 c.LocalOnly,
		"performance_mode":           c.PerformanceMode,
		"db_max_conns":               c.DBMaxConns,
		"db_connect_timeout_seconds": c.DBConnectTimeout.Seconds(),
		"shutdown_delay_seconds":     c.ShutdownDelay.Seconds(),
		"shutdown_grace_seconds":     c.ShutdownGrace.Seconds(),
		"smtp_configured":            c.SMTPHost != "",
		"tls_configured":             c.TLSCertPath != "" || c.TLSSelfSigned,
		"tls_self_signed":            c.TLSSelfSigned,
		"tls_require":                c.TLSRequire,
		"ca_bundle_configured":       c.CABundlePath != "",
		"ca_dir":                     c.CADir,
		"trust_dod_roots":            c.TrustDoDRoots,
		"usage_retention_days":       c.UsageRetentionDays,
		"audit_retention_days":       c.AuditRetentionDays,
		"otlp_endpoint":              c.OTELEndpoint,
		"stig_profile":               c.STIGProfile,
		"tls_revocation":             c.TLSRevocation,
		"offline":                    c.Offline,
		"price_catalog_url":          c.PriceCatalogURL,
		"price_catalog_signature":    !c.PriceCatalogSignatureOff,
		"price_catalog_keys":         len(c.PriceCatalogKeys),
		"inspect_proxy_addr":         c.InspectProxyAddr,
		"inspect_proxy_hosts":        c.InspectProxyHosts,
		"inspect_proxy_unknown":      c.InspectProxyUnknownHosts,
		"inspect_proxy_fail_mode":    c.InspectProxyFailMode,
		// Presence only, never the values: emails and group names identify
		// people and internal org structure (mirrors the secret handling
		// above).
		"bootstrap_admin_emails_count": len(c.BootstrapAdminEmails),
		"admin_groups_count":           len(c.AdminGroups),
	}
}

func scheme(url string) string {
	if i := strings.Index(url, "://"); i > 0 {
		return url[:i]
	}
	if url == "" {
		return ""
	}
	return "file"
}

// Load reads configuration from the process environment and validates it.
// It returns an error naming the offending variable so operators can fix the
// deployment without reading source (requirements/non-functional: startup
// validation fails fast with a human-readable message).
func Load() (*Config, error) {
	if err := checkSecuritySwitches(); err != nil {
		return nil, err
	}
	c := &Config{
		ListenAddr:            envOr("JANUS_LISTEN_ADDR", ":8080"),
		MetricsAddr:           envOr("JANUS_METRICS_ADDR", ":9464"),
		ContentSecurityPolicy: strings.ToLower(strings.TrimSpace(envOr("JANUS_CONTENT_SECURITY_POLICY", "report-only"))),
		PublicURL:             strings.TrimRight(envOr("JANUS_PUBLIC_URL", "http://localhost:8080"), "/"),
		TLSCertPath:           os.Getenv("JANUS_TLS_CERT_PATH"),
		TLSKeyPath:            os.Getenv("JANUS_TLS_KEY_PATH"),
		LogLevel:              envOr("JANUS_LOG_LEVEL", "info"),
		Environment:           envOr("JANUS_ENV", "production"),
		BuildVersion:          envOr("JANUS_BUILD_VERSION", DefaultBuildVersion),
		BuildSHA:              envOr("JANUS_BUILD_SHA", DefaultBuildSHA),
		BuildDate:             envOr("JANUS_BUILD_DATE", DefaultBuildDate),
		LicenseFile:           envOr("JANUS_LICENSE_FILE", ""),
		UpdateCheck:           envBool("JANUS_UPDATE_CHECK", false),
		Offline:               envBool("JANUS_OFFLINE", false),
		DatabaseURL:           envOr("JANUS_DATABASE_URL", DefaultDatabaseURL),
		OIDCProviderURL:       strings.TrimRight(os.Getenv("JANUS_OIDC_PROVIDER_URL"), "/"),
		OIDCClientID:          os.Getenv("JANUS_OIDC_CLIENT_ID"),
		OIDCClientSecret:      os.Getenv("JANUS_OIDC_CLIENT_SECRET"),
		OIDCEmailClaim:        envOr("JANUS_OIDC_EMAIL_CLAIM", "email"),
		OIDCNameClaim:         envOr("JANUS_OIDC_NAME_CLAIM", "name"),
		OIDCGroupsClaim:       envOr("JANUS_OIDC_GROUPS_CLAIM", "groups"),
		DevAuthEnabled:        envBool("JANUS_DEV_AUTH", false),
		LocalOnly:             envBool("JANUS_LOCAL_ONLY", false),
		ChatAutoTitle:         envBool("JANUS_CHAT_AUTO_TITLE", true),
		PerformanceMode:       envBool("JANUS_PERFORMANCE_MODE", false),
		SMTPHost:              os.Getenv("JANUS_SMTP_HOST"),
		SMTPUser:              os.Getenv("JANUS_SMTP_USER"),
		SMTPPass:              os.Getenv("JANUS_SMTP_PASSWORD"),
		SMTPFrom:              envOr("JANUS_SMTP_FROM", "janus@localhost"),
		CABundlePath:          os.Getenv("JANUS_CA_BUNDLE"),
		PurgeJobTimeUTC:       envOr("JANUS_PURGE_JOB_TIME_UTC", "02:00"),
		TroubleshootDir:       strings.TrimSpace(os.Getenv("JANUS_TROUBLESHOOT_DIR")),
		StorageMode:           strings.ToLower(strings.TrimSpace(os.Getenv("JANUS_STORAGE_MODE"))),
		S3Endpoint:            strings.TrimSpace(os.Getenv("JANUS_S3_ENDPOINT")),
		S3Bucket:              strings.TrimSpace(os.Getenv("JANUS_S3_BUCKET")),
		S3Region:              envOr("JANUS_S3_REGION", "us-east-1"),
		S3PathStyle:           envBool("JANUS_S3_PATH_STYLE", false),
		S3Prefix:              strings.TrimSpace(os.Getenv("JANUS_S3_PREFIX")),
		S3AccessKeyID:         strings.TrimSpace(os.Getenv("JANUS_S3_ACCESS_KEY_ID")),
		S3SecretAccessKey:     os.Getenv("JANUS_S3_SECRET_ACCESS_KEY"),
		S3CAFile:              strings.TrimSpace(os.Getenv("JANUS_S3_CA_FILE")),
		OIDCScopes:            splitList(envOr("JANUS_OIDC_SCOPES", "openid,profile,email,groups")),
		BootstrapAdminEmails:  lowerAll(splitList(os.Getenv("JANUS_BOOTSTRAP_ADMIN_EMAILS"))),
		AdminGroups:           normalizeSet(splitList(os.Getenv("JANUS_ADMIN_GROUPS"))),
	}
	// the standard OpenTelemetry variable wins; the JANUS_-prefixed
	// alias exists for deployments that namespace every variable.
	c.OTELEndpoint = envOr("OTEL_EXPORTER_OTLP_ENDPOINT", strings.TrimSpace(os.Getenv("JANUS_OTEL_EXPORTER_OTLP_ENDPOINT")))

	// Malformed database URLs are diagnosed by store.Open, which owns dialect
	// detection; config only records whether the embedded default applied.
	c.DatabaseURLDefaulted = strings.TrimSpace(os.Getenv("JANUS_DATABASE_URL")) == ""

	// STIG profile defaults: offline (no phone-home of any kind), license
	// sync pinned off, 30-month audit retention. An explicit setting that
	// contradicts a default is kept as given so stigprofile.Check can
	// refuse it by name instead of overriding it silently.
	c.STIGProfile = envBool("JANUS_STIG_PROFILE", false)
	auditRetentionDefault := 730
	rawRevocation := strings.ToLower(strings.TrimSpace(os.Getenv("JANUS_TLS_REVOCATION")))
	c.TLSRevocationExplicit = rawRevocation != ""
	switch rawRevocation {
	case "":
		c.TLSRevocation = "off"
		if c.STIGProfile {
			c.TLSRevocation = "hard"
		}
	case "off", "soft", "hard":
		c.TLSRevocation = rawRevocation
	default:
		return nil, fmt.Errorf("JANUS_TLS_REVOCATION must be off, soft or hard (got %q)", rawRevocation)
	}
	switch c.ContentSecurityPolicy {
	case "enforce", "report-only", "off":
	default:
		return nil, fmt.Errorf("JANUS_CONTENT_SECURITY_POLICY must be enforce, report-only or off (got %q)", c.ContentSecurityPolicy)
	}
	c.OCSPResponder = strings.TrimSpace(os.Getenv("JANUS_OCSP_RESPONDER"))
	if c.OCSPResponder != "" {
		if u, err := url.Parse(c.OCSPResponder); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("JANUS_OCSP_RESPONDER must be an http:// or https:// URL")
		}
	}
	if c.STIGProfile {
		c.UpdateCheckRequested = c.UpdateCheck
		c.UpdateCheck = false
		c.OfflineDisabled = !c.Offline && strings.TrimSpace(os.Getenv("JANUS_OFFLINE")) != ""
		c.Offline = true
		auditRetentionDefault = STIGMinAuditRetentionDays
	}

	var err error
	if raw, supplied := os.LookupEnv("JANUS_LICENSE_SYNC"); supplied {
		v, parseErr := strconv.ParseBool(strings.TrimSpace(raw))
		if parseErr != nil {
			return nil, fmt.Errorf("JANUS_LICENSE_SYNC must be a boolean")
		}
		c.LicenseSync = &v
	} else if c.STIGProfile {
		off := false
		c.LicenseSync = &off
	}
	if err := c.loadPriceCatalog(); err != nil {
		return nil, err
	}
	c.LicenseSyncToken, c.LicenseSyncTokenSet = os.LookupEnv("JANUS_LICENSE_SYNC_TOKEN")
	c.LicenseSyncToken = strings.TrimSpace(c.LicenseSyncToken)
	if len(c.LicenseSyncToken) > 4096 || strings.ContainsAny(c.LicenseSyncToken, "\r\n	 ") {
		return nil, fmt.Errorf("JANUS_LICENSE_SYNC_TOKEN has invalid format")
	}
	if err := c.loadChatSearch(); err != nil {
		return nil, err
	}
	if err := c.loadInspectProxy(); err != nil {
		return nil, err
	}
	if err := c.loadStorage(); err != nil {
		return nil, err
	}
	if c.SMTPPort, err = envInt("JANUS_SMTP_PORT", 587); err != nil {
		return nil, err
	}
	if c.SMTPPort < 1 || c.SMTPPort > 65535 {
		return nil, fmt.Errorf("JANUS_SMTP_PORT must be between 1 and 65535 (got %d)", c.SMTPPort)
	}
	if _, err := time.Parse("15:04", c.PurgeJobTimeUTC); err != nil {
		return nil, fmt.Errorf("JANUS_PURGE_JOB_TIME_UTC must be a time of day such as 02:00 or 14:30 (got %q)", c.PurgeJobTimeUTC)
	}
	if c.UsageRetentionDays, err = envInt("JANUS_USAGE_RETENTION_DAYS", 365); err != nil {
		return nil, err
	}
	if c.AuditRetentionDays, err = envInt("JANUS_AUDIT_RETENTION_DAYS", auditRetentionDefault); err != nil {
		return nil, err
	}
	// Zero reads as "keep forever" in many products; here the next purge would
	// delete the whole log.
	for key, days := range map[string]int{"JANUS_USAGE_RETENTION_DAYS": c.UsageRetentionDays, "JANUS_AUDIT_RETENTION_DAYS": c.AuditRetentionDays} {
		if days < 1 {
			return nil, fmt.Errorf("%s must be at least 1 day (got %d): a smaller value would delete the whole log; to keep records longer, set a larger number", key, days)
		}
	}
	if c.SessionTTL, err = envHours("JANUS_SESSION_TTL_HOURS", 24); err != nil {
		return nil, err
	}
	if c.SessionIdleTimeout, err = envHours("JANUS_SESSION_IDLE_TIMEOUT_HOURS", 4); err != nil {
		return nil, err
	}
	if c.ConfigCacheTTL, err = envSeconds("JANUS_CONFIG_CACHE_TTL_SECONDS", 5); err != nil {
		return nil, err
	}
	if c.DBMaxConns, err = envInt("JANUS_DB_MAX_CONNS", 25); err != nil {
		return nil, err
	}
	if c.DBMaxConns < 1 {
		return nil, fmt.Errorf("JANUS_DB_MAX_CONNS must be at least 1")
	}
	if c.DBConnectTimeout, err = envBoundedDuration("JANUS_DB_CONNECT_TIMEOUT", DefaultDBConnectTimeout, false, MaxDBConnectTimeout); err != nil {
		return nil, err
	}
	if c.DBConnectTimeout < MinDBConnectTimeout {
		return nil, fmt.Errorf("JANUS_DB_CONNECT_TIMEOUT must be at least %s (got %s)", MinDBConnectTimeout, c.DBConnectTimeout)
	}
	if c.ShutdownDelay, err = envBoundedDuration("JANUS_SHUTDOWN_DELAY", 0, true, MaxShutdownDelay); err != nil {
		return nil, err
	}
	if c.ShutdownGrace, err = envBoundedDuration("JANUS_SHUTDOWN_GRACE", DefaultShutdownGrace, false, MaxShutdownGrace); err != nil {
		return nil, err
	}
	if c.QuotaCheckpointEvery, err = envHours("JANUS_QUOTA_CHECKPOINT_INTERVAL_HOURS", 24); err != nil {
		return nil, err
	}
	if c.ReportRunTimeout, err = envDuration("JANUS_REPORT_RUN_TIMEOUT", 10*time.Minute, 30*time.Second, 24*time.Hour); err != nil {
		return nil, err
	}
	if c.ReportExportTTL, err = envDuration("JANUS_REPORT_EXPORT_TTL", 30*24*time.Hour, time.Hour, 366*24*time.Hour); err != nil {
		return nil, err
	}
	if c.ReportWorkers, err = envInt("JANUS_REPORT_WORKERS", 1); err != nil {
		return nil, err
	}
	if c.ReportWorkers < 0 || c.ReportWorkers > 64 {
		return nil, fmt.Errorf("JANUS_REPORT_WORKERS must be between 0 and 64")
	}
	if c.ReportMaxConcurrent, err = envInt("JANUS_REPORT_MAX_CONCURRENT", 2); err != nil {
		return nil, err
	}
	if c.ReportMaxConcurrent < 1 || c.ReportMaxConcurrent > 256 {
		return nil, fmt.Errorf("JANUS_REPORT_MAX_CONCURRENT must be between 1 and 256")
	}
	if c.ReportScheduleSlots, err = envInt("JANUS_REPORT_SCHEDULE_SLOTS", 1); err != nil {
		return nil, err
	}
	if c.ReportScheduleSlots < 0 || c.ReportScheduleSlots > 256 {
		return nil, fmt.Errorf("JANUS_REPORT_SCHEDULE_SLOTS must be between 0 and 256")
	}
	switch c.ReportExecutor = strings.ToLower(strings.TrimSpace(os.Getenv("JANUS_REPORT_EXECUTOR"))); c.ReportExecutor {
	case "":
		c.ReportExecutor = "planner"
	case "planner", "single":
	default:
		return nil, fmt.Errorf("JANUS_REPORT_EXECUTOR must be planner or single")
	}
	// Default 2 minutes: discovery doubles as the upstream reachability
	// probe (it records each upstream's last check and error), so a short
	// cadence is what makes the admin Upstreams view and managed-model
	// fallback react to an outage in minutes rather than an hour. It is a
	// single GET /models per upstream per cycle. Admins can change it at
	// runtime from System → Model discovery without a restart.
	if c.DiscoveryInterval, err = envMinutes("JANUS_DISCOVERY_INTERVAL_MINUTES", 2); err != nil {
		return nil, err
	}
	if c.UpstreamConnTimeout, err = envSeconds("JANUS_UPSTREAM_CONNECT_TIMEOUT_SECONDS", 10); err != nil {
		return nil, err
	}
	if c.UpstreamTTFBTimeout, err = envSeconds("JANUS_UPSTREAM_TTFB_TIMEOUT_SECONDS", 30); err != nil {
		return nil, err
	}
	if c.UpstreamTotalTimeout, err = envSeconds("JANUS_UPSTREAM_TOTAL_TIMEOUT_SECONDS", 600); err != nil {
		return nil, err
	}
	if c.OTELExportInterval, err = envSeconds("JANUS_OTEL_EXPORT_INTERVAL_SECONDS", 30); err != nil {
		return nil, err
	}
	maxBytes, err := envInt("JANUS_MAX_RESPONSE_BYTES", 100*1024*1024)
	if err != nil {
		return nil, err
	}
	if maxBytes < 1 {
		return nil, fmt.Errorf("JANUS_MAX_RESPONSE_BYTES must be at least 1 (got %d): no answer would fit", maxBytes)
	}
	c.MaxResponseBytes = int64(maxBytes)

	if c.EncryptionKey, err = loadEncryptionKey(); err != nil {
		return nil, err
	}
	if c.TrustedProxies, err = parseCIDRs(os.Getenv("JANUS_TRUSTED_PROXIES")); err != nil {
		return nil, err
	}
	if (c.TLSCertPath == "") != (c.TLSKeyPath == "") {
		return nil, fmt.Errorf("JANUS_TLS_CERT_PATH and JANUS_TLS_KEY_PATH must be set together")
	}
	c.TLSSelfSigned = TLSSelfSignedFromEnv()
	c.TLSRequire = envBool("JANUS_TLS_REQUIRE", false)
	if c.TLSSelfSigned && c.TLSCertPath != "" {
		return nil, fmt.Errorf("set either JANUS_TLS_CERT_PATH/JANUS_TLS_KEY_PATH (an issued certificate) or JANUS_TLS_SELF_SIGNED=true, not both")
	}
	c.TLSSelfSignedNames = strings.FieldsFunc(os.Getenv("JANUS_TLS_SELF_SIGNED_NAMES"), func(r rune) bool { return r == ',' || r == ' ' })
	if c.TLSSelfSignedDays, err = envInt("JANUS_TLS_SELF_SIGNED_DAYS", 365); err != nil {
		return nil, err
	}
	if c.TLSSelfSignedDays < 1 || c.TLSSelfSignedDays > 1095 {
		return nil, fmt.Errorf("JANUS_TLS_SELF_SIGNED_DAYS must be between 1 and 1095 (got %d)", c.TLSSelfSignedDays)
	}
	if c.TLSRequire && c.TLSCertPath == "" && !c.TLSSelfSigned {
		return nil, fmt.Errorf("JANUS_TLS_REQUIRE=true needs Janus to serve TLS itself: set JANUS_TLS_CERT_PATH and JANUS_TLS_KEY_PATH (for example a cert-manager Secret), or JANUS_TLS_SELF_SIGNED=true")
	}
	c.CADir = strings.TrimSpace(os.Getenv("JANUS_CA_DIR"))
	c.TrustDoDRoots = envBool("JANUS_TRUST_DOD_ROOTS", fipsmode.IsFIPSEdition())
	if c.CABundle, err = loadCABundle(c.CABundlePath); err != nil {
		return nil, err
	}
	c.CookieSecure = envBool("JANUS_COOKIE_SECURE", strings.HasPrefix(c.PublicURL, "https://"))

	// An identity provider is optional: with none configured Janus offers
	// local accounts (first run creates the administrator). But a HALF
	// configured one is a mistake, so all-or-nothing is enforced.
	if !c.DevAuth() && c.OIDCEnabled() {
		missing := []string{}
		if c.OIDCClientID == "" {
			missing = append(missing, "JANUS_OIDC_CLIENT_ID")
		}
		if c.OIDCClientSecret == "" {
			missing = append(missing, "JANUS_OIDC_CLIENT_SECRET")
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("JANUS_OIDC_PROVIDER_URL is set, so %s must be set too", strings.Join(missing, ", "))
		}
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return nil, fmt.Errorf("JANUS_LOG_LEVEL must be one of debug, info, warn, error (got %q)", c.LogLevel)
	}
	if c.STIGProfile {
		// stigprofile.Check refuses JANUS_DEV_AUTH with a named error,
		// whatever JANUS_DEV_AUTH_ALLOW_UNSAFE says.
		return c, nil
	}
	if c.DevAuthEnabled && !DevAuthCompiled {
		return nil, fmt.Errorf("JANUS_DEV_AUTH is not available in the Janus FIPS edition; use local accounts or an identity provider")
	}
	if err := devAuthGuard(c); err != nil {
		return nil, err
	}
	return c, nil
}

// DevAuth reports whether the JANUS_DEV_AUTH evaluation sign-in is on. It is
// always false in the Janus FIPS edition, where DevAuthCompiled is a false
// constant and every branch guarded by DevAuth is compiled away. Use it, not
// the DevAuthEnabled field, in code paths.
func (c *Config) DevAuth() bool { return DevAuthCompiled && c.DevAuthEnabled && !c.STIGProfile }

// devAuthGuard refuses to boot with the JANUS_DEV_AUTH authentication bypass on
// anything that looks production-facing. Two independent tripwires:
//
//   - JANUS_ENV is explicitly "production" (the raw variable is consulted, not
//     the defaulted field, so the loopback quick start — which sets neither —
//     keeps working);
//   - the public URL is not loopback/localhost, i.e. the deployment is
//     reachable by other people.
//
// JANUS_DEV_AUTH_ALLOW_UNSAFE=true overrides both for intentional, isolated
// demos; the startup warning still fires.
func devAuthGuard(c *Config) error {
	if !c.DevAuthEnabled || envBool("JANUS_DEV_AUTH_ALLOW_UNSAFE", false) {
		return nil
	}
	const remedy = "configure OIDC (JANUS_OIDC_PROVIDER_URL, JANUS_OIDC_CLIENT_ID, JANUS_OIDC_CLIENT_SECRET) instead, or set JANUS_DEV_AUTH_ALLOW_UNSAFE=true only for an intentional, isolated demo"
	// The raw JANUS_ENV on purpose: unset defaults to "production" in
	// c.Environment, but the documented quick start (make run, docker run
	// on 127.0.0.1) leaves it unset. A reachable deployment is stopped by
	// the loopback check below whatever JANUS_ENV says.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("JANUS_ENV")), "production") {
		return fmt.Errorf("JANUS_DEV_AUTH=true signs in any email address with no identity provider, and JANUS_ENV=production: refusing to start; %s", remedy)
	}
	if !isLoopbackURL(c.PublicURL) {
		return fmt.Errorf("JANUS_DEV_AUTH=true signs in any email address with no identity provider, but JANUS_PUBLIC_URL (%s) is not loopback, so other people can reach this deployment: refusing to start; %s", c.PublicURL, remedy)
	}
	return nil
}

// isLoopbackURL reports whether the URL's host is localhost or a loopback IP.
func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// loadEncryptionKey resolves the AES-256-GCM key used for upstream credential
// storage. A 32-byte key is required; hex and base64-ish raw forms are accepted.
func loadEncryptionKey() ([]byte, error) {
	raw := os.Getenv("JANUS_ENCRYPTION_KEY")
	if raw == "" {
		return nil, fmt.Errorf("JANUS_ENCRYPTION_KEY is required: supply 32 bytes (64 hex characters), e.g. `openssl rand -hex 32`")
	}
	key, err := decodeKey(raw)
	if err != nil {
		return nil, fmt.Errorf("JANUS_ENCRYPTION_KEY is invalid: %w", err)
	}
	return key, nil
}

// loadCABundle builds the outbound trust store: the system roots extended with
// every PEM certificate in the JANUS_CA_BUNDLE file. It returns nil (default
// verification) when the variable is unset, and fails fast with a
// named-variable error when the file is unreadable or contains no usable PEM
// certificate, so a mistyped path is caught at startup rather than as x509
// errors on the first upstream call.
func loadCABundle(path string) (*x509.CertPool, error) {
	if path == "" {
		return nil, nil
	}
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("JANUS_CA_BUNDLE points to %q which cannot be read: %v", path, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		// Distroless images may ship no system store at all; the operator's
		// bundle is then the entire trust store.
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("JANUS_CA_BUNDLE file %q contains no valid PEM certificates", path)
	}
	return pool, nil
}

// TLSClientConfig returns a tls.Config for outbound connections, or nil
// when nothing differs from Go's defaults. Once the trust store is
// configured (main does it at startup) it is the trust store's config:
// system roots, DoD roots, JANUS_CA_BUNDLE, JANUS_CA_DIR and uploads, with
// revocation checking when that is on. Long-lived HTTP clients should use
// truststore.Transport instead, which also follows later changes.
func (c *Config) TLSClientConfig() *tls.Config {
	if truststore.Configured() {
		return truststore.ClientConfig()
	}
	if c.CABundle == nil && (c.TLSRevocation == "" || c.TLSRevocation == "off") {
		return nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CABundle != nil {
		cfg.RootCAs = c.CABundle
	}
	if c.TLSRevocation == "soft" || c.TLSRevocation == "hard" {
		cfg = revocation.Wrap(cfg)
	}
	return cfg
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// TLSSelfSignedFromEnv reads JANUS_TLS_SELF_SIGNED the way Load does. The
// health probe is a process of its own that does not load the configuration;
// reading the switch differently made it speak plain HTTP to a TLS listener.
func TLSSelfSignedFromEnv() bool { return envBool("JANUS_TLS_SELF_SIGNED", false) }

func envBool(key string, def bool) bool {
	if v, ok := parseSwitch(os.Getenv(key)); ok {
		return v
	}
	return def
}

func parseSwitch(raw string) (value, ok bool) {
	switch strings.TrimSpace(strings.ToLower(raw)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	}
	return false, false
}

// securitySwitches are the true/false settings that protect the deployment. A
// misspelled value must not leave one silently at its default.
var securitySwitches = []string{
	"JANUS_OFFLINE", "JANUS_STIG_PROFILE", "JANUS_TLS_REQUIRE", "JANUS_TLS_SELF_SIGNED", "JANUS_TRUST_DOD_ROOTS",
	"JANUS_COOKIE_SECURE", "JANUS_UPDATE_CHECK", "JANUS_PRICE_CATALOG_REQUIRE_SIGNATURE", "JANUS_DEV_AUTH", "JANUS_DEV_AUTH_ALLOW_UNSAFE",
}

func checkSecuritySwitches() error {
	for _, key := range securitySwitches {
		raw := strings.TrimSpace(os.Getenv(key))
		if _, ok := parseSwitch(raw); raw != "" && !ok {
			return fmt.Errorf("%s must be true or false (1, yes, on, 0, no and off also work; got %q)", key, raw)
		}
	}
	return nil
}

func envInt(key string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer (got %q)", key, v)
	}
	return n, nil
}

// envDuration reads a Go duration ("10m", "90s"); a bare integer means
// seconds. The value must lie within [lo, hi].
func envDuration(key string, def, lo, hi time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		n, nerr := strconv.Atoi(v)
		if nerr != nil {
			return 0, fmt.Errorf("%s must be a duration such as 10m or 90s (got %q)", key, v)
		}
		d = time.Duration(n) * time.Second
	}
	if d < lo || d > hi {
		return 0, fmt.Errorf("%s must be between %s and %s (got %s)", key, lo, hi, d)
	}
	return d, nil
}

func envHours(key string, def int) (time.Duration, error) {
	n, err := envInt(key, def)
	if err != nil {
		return 0, err
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return time.Duration(n) * time.Hour, nil
}

func envMinutes(key string, def int) (time.Duration, error) {
	n, err := envInt(key, def)
	if err != nil {
		return 0, err
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return time.Duration(n) * time.Minute, nil
}

func envSeconds(key string, def int) (time.Duration, error) {
	n, err := envInt(key, def)
	if err != nil {
		return 0, err
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return time.Duration(n) * time.Second, nil
}

// Shutdown timing bounds. The maxima only catch typos (a value in
// milliseconds, a stray extra digit): a pod that waits longer than this on
// SIGTERM is almost certainly misconfigured, and the kubelet would kill it at
// terminationGracePeriodSeconds anyway.
const (
	DefaultShutdownGrace = 30 * time.Second
	MaxShutdownDelay     = 5 * time.Minute
	MaxShutdownGrace     = time.Hour
)

// Database connect timeout bounds (JANUS_DB_CONNECT_TIMEOUT). Below a second
// a TLS handshake to a busy server can fail spuriously; above two minutes the
// timeout no longer beats the kernel's own SYN retries.
const (
	DefaultDBConnectTimeout = 5 * time.Second
	MinDBConnectTimeout     = time.Second
	MaxDBConnectTimeout     = 2 * time.Minute
)

// envBoundedDuration reads a timing variable (shutdown delay and grace, the
// database connect timeout). It takes a Go
// duration ("15s", "1m30s") or a bare number of seconds ("15"). allowZero
// admits 0 (the delay's "off"); negative values and values above max are
// refused, naming the variable.
func envBoundedDuration(key string, def time.Duration, allowZero bool, max time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	var d time.Duration
	if n, err := strconv.ParseFloat(v, 64); err == nil {
		switch {
		case math.IsNaN(n) || math.IsInf(n, 0):
			return 0, fmt.Errorf("%s must be a duration such as 15s or a number of seconds (got %q)", key, v)
		case n < 0:
			return 0, fmt.Errorf("%s must not be negative (got %q)", key, v)
		case n > max.Seconds():
			return 0, fmt.Errorf("%s must be at most %s (got %q)", key, max, v)
		}
		d = time.Duration(n * float64(time.Second))
	} else {
		parsed, perr := time.ParseDuration(v)
		if perr != nil {
			return 0, fmt.Errorf("%s must be a duration such as 15s or a number of seconds (got %q)", key, v)
		}
		d = parsed
	}
	switch {
	case d < 0:
		return 0, fmt.Errorf("%s must not be negative (got %q)", key, v)
	case d == 0 && !allowZero:
		return 0, fmt.Errorf("%s must be greater than zero (got %q)", key, v)
	case d > max:
		return 0, fmt.Errorf("%s must be at most %s (got %q)", key, max, v)
	}
	return d, nil
}

func splitList(v string) []string {
	fields := strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '	' })
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func lowerAll(in []string) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = strings.ToLower(v)
	}
	return out
}

// normalizeSet lowercases every entry, drops duplicates, and sorts the result
// so downstream comparisons and logs are deterministic regardless of the
// order the operator wrote the list in.
func normalizeSet(in []string) []string {
	out := lowerAll(in)
	slices.Sort(out)
	return slices.Compact(out)
}

func parseCIDRs(v string) ([]*net.IPNet, error) {
	out := []*net.IPNet{}
	for _, item := range splitList(v) {
		if !strings.Contains(item, "/") {
			ip := net.ParseIP(item)
			if ip == nil {
				return nil, fmt.Errorf("JANUS_TRUSTED_PROXIES contains %q which is not an IP address or CIDR block", item)
			}
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		_, network, err := net.ParseCIDR(item)
		if err != nil {
			return nil, fmt.Errorf("JANUS_TRUSTED_PROXIES contains %q which is not a valid CIDR block", item)
		}
		out = append(out, network)
	}
	return out, nil
}

// OIDCEnabled reports whether an identity provider is configured. Without
// one, sign-in is by local account (see internal/httpapi/local_auth.go).
func (c *Config) OIDCEnabled() bool { return c.OIDCProviderURL != "" }

// loadChatSearch validates JANUS_CHAT_SEARCH_SEARXNG_URL.
func (c *Config) loadChatSearch() error {
	raw := strings.TrimRight(strings.TrimSpace(os.Getenv("JANUS_CHAT_SEARCH_SEARXNG_URL")), "/")
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return fmt.Errorf("JANUS_CHAT_SEARCH_SEARXNG_URL must look like http://searxng:8080")
	}
	c.ChatSearchSearXNGURL = raw
	return nil
}

// DefaultInspectProxyHosts are the AI API hosts the inspecting proxy
// decrypts when JANUS_INSPECT_PROXY_HOSTS is unset. Sign-in, OAuth and
// telemetry hosts are deliberately absent: they are only ever tunnelled.
var DefaultInspectProxyHosts = []string{
	"api.anthropic.com", "api.openai.com", "chatgpt.com",
	"generativelanguage.googleapis.com", "cloudcode-pa.googleapis.com",
	"api.x.ai", "api.mistral.ai",
}

// loadInspectProxy validates the inspecting proxy variables. The proxy is
// off unless JANUS_INSPECT_PROXY_ADDR is set; when it is on, the CA files
// are required so a half-configured proxy fails at startup.
func (c *Config) loadInspectProxy() error {
	c.InspectProxyAddr = strings.TrimSpace(os.Getenv("JANUS_INSPECT_PROXY_ADDR"))
	c.InspectProxyCACert = strings.TrimSpace(os.Getenv("JANUS_INSPECT_PROXY_CA_CERT"))
	c.InspectProxyCAKey = strings.TrimSpace(os.Getenv("JANUS_INSPECT_PROXY_CA_KEY"))
	c.InspectProxyCARoot = strings.TrimSpace(os.Getenv("JANUS_INSPECT_PROXY_CA_ROOT"))
	c.InspectProxyPublicAddr = strings.TrimSpace(os.Getenv("JANUS_INSPECT_PROXY_PUBLIC_ADDR"))
	c.InspectProxyUnknownHosts = strings.ToLower(strings.TrimSpace(envOr("JANUS_INSPECT_PROXY_UNKNOWN_HOSTS", "tunnel")))
	switch c.InspectProxyUnknownHosts {
	case "tunnel", "deny":
	default:
		return fmt.Errorf("JANUS_INSPECT_PROXY_UNKNOWN_HOSTS must be tunnel or deny (got %q)", c.InspectProxyUnknownHosts)
	}
	c.InspectProxyFailMode = strings.ToLower(strings.TrimSpace(envOr("JANUS_INSPECT_PROXY_FAIL_MODE", "closed")))
	switch c.InspectProxyFailMode {
	case "closed", "open":
	default:
		return fmt.Errorf("JANUS_INSPECT_PROXY_FAIL_MODE must be closed or open (got %q)", c.InspectProxyFailMode)
	}
	hosts := DefaultInspectProxyHosts
	if raw, ok := os.LookupEnv("JANUS_INSPECT_PROXY_HOSTS"); ok {
		hosts = splitList(raw)
	}
	c.InspectProxyHosts = nil
	for _, h := range normalizeSet(hosts) {
		name := strings.TrimPrefix(h, "*.")
		if name == "" || strings.ContainsAny(name, "/:*@") || strings.HasPrefix(name, ".") {
			return fmt.Errorf("JANUS_INSPECT_PROXY_HOSTS must list host names such as api.anthropic.com or *.example.com (got %q)", h)
		}
		c.InspectProxyHosts = append(c.InspectProxyHosts, h)
	}
	if c.InspectProxyAddr == "" {
		return nil
	}
	if c.InspectProxyCACert == "" || c.InspectProxyCAKey == "" {
		return fmt.Errorf("JANUS_INSPECT_PROXY_CA_CERT and JANUS_INSPECT_PROXY_CA_KEY are required when JANUS_INSPECT_PROXY_ADDR is set")
	}
	if c.InspectProxyPublicAddr != "" {
		host, port, err := net.SplitHostPort(c.InspectProxyPublicAddr)
		if err != nil || host == "" || port == "" || strings.ContainsAny(c.InspectProxyPublicAddr, "/@") {
			return fmt.Errorf("JANUS_INSPECT_PROXY_PUBLIC_ADDR must be host:port, such as janus-proxy.example.com:3128 (got %q)", c.InspectProxyPublicAddr)
		}
		return nil
	}
	c.InspectProxyPublicAddr = defaultInspectProxyPublicAddr(c.PublicURL, c.InspectProxyAddr)
	return nil
}

// defaultInspectProxyPublicAddr is the address people reach the proxy at
// when JANUS_INSPECT_PROXY_PUBLIC_ADDR is unset: the host of the public
// URL and the port the proxy listens on.
func defaultInspectProxyPublicAddr(publicURL, listenAddr string) string {
	port := "3128"
	if _, p, err := net.SplitHostPort(listenAddr); err == nil && p != "" {
		port = p
	}
	host := "localhost"
	if u, err := url.Parse(publicURL); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	return net.JoinHostPort(host, port)
}

// loadStorage validates the file storage variables. Mode "s3" needs an
// endpoint, bucket and both credential halves, so a half-configured
// deployment fails at startup rather than on the first upload.
func (c *Config) loadStorage() error {
	raw := strings.TrimSpace(os.Getenv("JANUS_STORAGE_MAX_OBJECT_BYTES"))
	c.StorageMaxObjectBytes = 25 << 20
	c.ChatMaxUploadBytes = 20 << 20
	if v := strings.TrimSpace(os.Getenv("JANUS_CHAT_MAX_UPLOAD_BYTES")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return fmt.Errorf("JANUS_CHAT_MAX_UPLOAD_BYTES must be a positive integer")
		}
		c.ChatMaxUploadBytes = n
	}
	if raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v <= 0 {
			return fmt.Errorf("JANUS_STORAGE_MAX_OBJECT_BYTES must be a positive integer")
		}
		c.StorageMaxObjectBytes = v
	}
	switch c.StorageMode {
	case "", "database":
		return nil
	case "s3":
	default:
		return fmt.Errorf("JANUS_STORAGE_MODE must be \"database\" or \"s3\"")
	}
	var missing []string
	for name, v := range map[string]string{
		"JANUS_S3_ENDPOINT": c.S3Endpoint, "JANUS_S3_BUCKET": c.S3Bucket,
		"JANUS_S3_ACCESS_KEY_ID": c.S3AccessKeyID, "JANUS_S3_SECRET_ACCESS_KEY": c.S3SecretAccessKey,
	} {
		if v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("JANUS_STORAGE_MODE=s3 requires %s", strings.Join(missing, ", "))
	}
	if c.S3CAFile != "" {
		pemBytes, err := os.ReadFile(c.S3CAFile)
		if err != nil {
			return fmt.Errorf("JANUS_S3_CA_FILE points to %q which cannot be read: %v", c.S3CAFile, err)
		}
		if !x509.NewCertPool().AppendCertsFromPEM(pemBytes) {
			return fmt.Errorf("JANUS_S3_CA_FILE file %q contains no valid PEM certificates", c.S3CAFile)
		}
		c.S3CABundle = string(pemBytes)
	}
	return nil
}

// loadPriceCatalog reads the JANUS_PRICE_CATALOG_* variables.
func (c *Config) loadPriceCatalog() error {
	if raw, ok := os.LookupEnv("JANUS_PRICE_CATALOG_REFRESH"); ok && strings.TrimSpace(raw) != "" {
		var on bool
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "daily", "on", "true", "1", "yes":
			on = true
		case "off", "false", "0", "no", "never":
		default:
			return fmt.Errorf("JANUS_PRICE_CATALOG_REFRESH must be daily or off (got %q)", raw)
		}
		c.PriceCatalogRefresh = &on
	}
	c.PriceCatalogURL = strings.TrimSpace(os.Getenv("JANUS_PRICE_CATALOG_URL"))
	if c.PriceCatalogURL != "" {
		if u, err := url.Parse(c.PriceCatalogURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return fmt.Errorf("JANUS_PRICE_CATALOG_URL must be an http:// or https:// URL without credentials")
		}
	}
	c.PriceCatalogSignatureOff = !envBool("JANUS_PRICE_CATALOG_REQUIRE_SIGNATURE", true)
	for _, k := range splitList(os.Getenv("JANUS_PRICE_CATALOG_KEYS")) {
		raw, err := base64.StdEncoding.DecodeString(k)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return fmt.Errorf("JANUS_PRICE_CATALOG_KEYS must list base64 Ed25519 public keys (32 bytes each)")
		}
		c.PriceCatalogKeys = append(c.PriceCatalogKeys, k)
	}
	return nil
}

// RemovedVariable is an environment variable an earlier release read and
// this one ignores, with the line logged once at startup when it is set.
type RemovedVariable struct {
	Name    string
	Message string
}

// removedVariables lists environment variables that no longer do anything.
var removedVariables = []RemovedVariable{
	{
		Name: "JANUS_CHAT_PREVIEW",
		Message: "JANUS_CHAT_PREVIEW is ignored: Janus Chat is no longer a preview and is turned on or off in " +
			"Administration → Chat. Remove the variable from the deployment.",
	},
}

// RemovedVariablesSet returns the removed variables that are set in the
// environment (to any value), so startup can warn about each one once.
func RemovedVariablesSet() []RemovedVariable {
	var out []RemovedVariable
	for _, v := range removedVariables {
		if _, ok := os.LookupEnv(v.Name); ok {
			out = append(out, v)
		}
	}
	return out
}
