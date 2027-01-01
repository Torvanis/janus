# Janus Edge

**A self-hosted gateway for organizational AI access, policy, and visibility.**

Janus provides a shared API and web workspace for accessing AI providers and
self-hosted models. Manage identities, model access, team usage, quotas,
security policies, and reporting without distributing upstream credentials
to every client.

- **Provider and model management:** discover upstream models, manage access
  grants, and expose managed model names with routing and fallback policies.
- **Personal and team workspaces:** users see their own access and team
  memberships; administrators manage teams and CSV imports under
  **Administration → People → Teams**, alongside Users and Groups.
- **Usage and reporting:** request, token, cost, latency, and quota views;
  usage, spend, forecast, chargeback, reliability and safety reports from
  templates or a builder (calculated columns, pivots, comparisons,
  drill-down), answered from hourly summaries in a fair queue with progress,
  and scheduled to people by email or webhook.
- **Quotas:** token, spend and request quotas, plus media quotas on images,
  video minutes, sound and transcription minutes (or their spend) that refuse
  a request before anything is made.
- **Janus Chat:** attachments, web search and tools, images (including
  editing and combining pictures), video, music and searching your past
  chats. Janus can be installed on a phone or desktop as an app (it needs
  HTTPS with a certificate the browser trusts).
- **Coding tools on vendor plans:** an optional inspecting proxy
  (`JANUS_INSPECT_PROXY_ADDR`) records and applies Security Gateway policies to
  Claude Code, Codex, Gemini CLI and similar tools signed in with a vendor
  plan, and each group can be blocked from them; built-in tool checks do the
  same through the tools' own hooks, without a proxy. Gemini CLI and Google
  SDKs can also call Janus directly on the native Gemini API (`/v1beta`).
- **Self-hosted media engines:** image, video and speech engines (vLLM-Omni,
  SGLang Diffusion, LocalAI, ComfyUI workflow templates) are discovered,
  metered and checked, with video jobs and generated files kept by Janus
  (90 days, 2 GB per person by default) and image and video safety checks.
- **Security controls:** configurable policies and classifier integrations,
  findings, and explicitly enabled troubleshooting captures.
- **Identity:** local accounts with optional TOTP, OIDC, directory integration,
  and provisioning. Availability of advanced features depends on the edition.
- **Self-hosting:** one executable with an embedded web UI, container images,
  SQLite for evaluation, and PostgreSQL for production deployments.
- **Editions.** Janus needs a license key. The Community key (25 active
  users, one node) is free at <https://janusedge.com/download#community-key>;
  Business and Enterprise keys are verified offline. Without any key the
  gateway is unlicensed: what is configured keeps running, creating new items
  is paused until a key is installed.

Product information and licensing: [janusedge.com](https://janusedge.com).

## Release 2027.1.1

Versions use **YEAR.MONTH.RELEASE_NUMBER**. The release tag is `v2027.1.1`.

- [Releases and downloads](https://github.com/torvanis/janus/releases)
- Container: `ghcr.io/torvanis/janus:2027.1.1` (public, Linux amd64/arm64); alternatively build locally using the Dockerfile below.
- [Linux server installer and architecture archives](https://github.com/Torvanis/janus/releases/tag/v2027.1.1): see [Install on a Linux server](#install-on-a-linux-server)
- [Helm chart installation guide](charts/janus-helm-chart/README.md): bundled single-instance PostgreSQL by default, existing PostgreSQL, or SQLite **for evaluation only**.
- [Download Helm chart 2027.1.1](https://github.com/Torvanis/janus/releases/download/v2027.1.1/janus-helm-chart-2027.1.1.tgz)
- Offline container images for air-gapped installs: `janus-container-image-2027.1.1-linux-amd64.tar` and `janus-container-image-2027.1.1-linux-arm64.tar` on the [release page](https://github.com/Torvanis/janus/releases/tag/v2027.1.1) (`docker load -i` or `podman load -i`).
- **Janus FIPS edition** (Business): `ghcr.io/torvanis/janus:2027.1.1-fips`, plus `janus-fips_2027.1.1_linux_<arch>.tar.gz` and `janus-fips-container-image-2027.1.1-linux-<arch>.tar` on the release page. See [FIPS edition and STIG profile](#fips-edition-and-stig-profile).
- [Release notes](CHANGELOG.md)

Use a versioned image or an immutable digest rather than an unpinned tag.

## Install on a Linux server

On any systemd distribution (tested on Ubuntu 24.04 and Rocky Linux 9) with
Python 3.9+ and openssl:

```sh
curl -fLO https://github.com/Torvanis/janus/releases/download/v2027.1.1/install.py
sudo python3 install.py --admin-email you@example.com --hostname ai.example.com
```

Janus runs as a `janus` system service with HTTPS on port 443; port 80
redirects to HTTPS. A self-signed certificate is created on first install.
Replace it with your own, or with Let's Encrypt:

```sh
sudo janus-ctl cert install --cert fullchain.pem --key privkey.pem
sudo janus-ctl cert acme --domain ai.example.com --email you@example.com
```

`sudo janus-ctl status | upgrade | uninstall` manage it afterwards. Details,
PostgreSQL and offline installation: [deploy/README.md](deploy/README.md#linux-server-systemd).

## Quick start with a container

Requires Docker and OpenSSL. Pull `ghcr.io/torvanis/janus:2027.1.1` or build
the image from a checkout of this release (see Build from source):

```sh
docker build -t janus:2027.1.1 .
```

This starts a **local evaluation** instance;
complete initial administrator setup before exposing it to other machines.

Generate a persistent encryption key once. Keep this file private and back it
up with the database. Do not regenerate the key for an existing installation.

```sh
umask 077
printf 'JANUS_ENCRYPTION_KEY=%s\n' "$(openssl rand -hex 32)" > janus.env

docker run -d --name janus \
  --restart unless-stopped \
  --stop-timeout 45 \
  -p 127.0.0.1:8080:8080 \
  --env-file janus.env \
  -e JANUS_PUBLIC_URL=http://localhost:8080 \
  -v janus-data:/data \
  janus:2027.1.1
```

Open **http://localhost:8080** and create the first administrator. There is no
shared default administrator password. After setup:

1. Install a license key under Administration → Settings → License & updates
   (paste the key or the activation code from the portal), or mount it and set
   `JANUS_LICENSE_FILE`. **A license key is required; the Community key is
   free** at <https://janusedge.com/download#community-key>. Until a key is installed
   every page shows a banner and creating new tokens, models, quotas, rules and
   teams answers 402 `license.required`; installing the key and first-run setup
   are never blocked.
2. Add an upstream and its credentials.
3. Discover and enable the models you want to expose.
4. Grant access to users, groups, or teams.
5. Create a client API token and follow the in-product connection instructions.
6. Set quotas and security policies as appropriate for your deployment.

The named volume preserves the evaluation database across container restarts.
`--stop-timeout 45` lets running answers finish when the container stops; Docker
otherwise kills it after 10 seconds.
Use the same encryption key on every restart and on every replica. Run no more
gateway replicas than the key's node count (Community: one): a replica outside
the licensed count stops serving after 15 minutes (`/readyz` 503, reason
`license_node_limit`).

## Docker Compose with PostgreSQL

For one server and a small team, the release attaches
`janus-compose-bundle-<version>.tar.gz` (listed in `SHA256SUMS`): Janus and
PostgreSQL 16, both pinned by digest, HTTPS with a self-signed certificate
(or your own, or Let's Encrypt through an optional Caddy container), and a
`setup.py` that creates the first administrator before the port is published.

```sh
sha256sum -c --ignore-missing SHA256SUMS
tar xzf janus-compose-bundle-<version>.tar.gz && cd janus-compose
python3 setup.py --admin-email you@example.com --hostname ai.example.com
```

Backup, restore, certificates and upgrades: [deploy/compose/README.md](deploy/compose/README.md).

## Configuration

Janus reads configuration from environment variables. Common settings:

| Variable | Purpose |
| --- | --- |
| `JANUS_ENCRYPTION_KEY` | Required 32-byte encryption key, encoded as 64 hexadecimal characters. |
| `JANUS_PUBLIC_URL` | Browser-facing URL, including scheme. Use HTTPS for shared installations. |
| `JANUS_LISTEN_ADDR` | HTTP bind address; the container listens on port 8080. |
| `JANUS_METRICS_ADDR` | Address of the separate Prometheus `/metrics` listener; defaults to `:9464`, `off` turns it off. `/metrics` is never served on the main port. Metrics name every upstream and model and carry usage and spend totals: keep this port inside your network. |
| `JANUS_CONTENT_SECURITY_POLICY` | Content security policy for the web console: `report-only` (default), `enforce`, or `off` (framing rules only). Browsers report would-be refusals to `POST /csp-report`. |
| `JANUS_DATABASE_URL` | Database connection string; defaults to `sqlite:///data/janus.db`. |
| `JANUS_OIDC_PROVIDER_URL` | Optional OIDC issuer URL. |
| `JANUS_OIDC_CLIENT_ID` | OIDC client identifier; required when configuring the environment-based provider. |
| `JANUS_OIDC_CLIENT_SECRET` | OIDC client secret; required with that provider. |
| `JANUS_BOOTSTRAP_ADMIN_EMAILS` | Optional comma-separated administrator emails for external identity sign-in. Administrators take license seats like everyone else (group admins and pre-created admin accounts included); only a bootstrap address, and the administrator created by first-run setup, can sign in when every seat is used. An account that came from a sign-in provider is promoted only through that provider. While an address is listed, directory sync (SCIM) cannot switch its account off. |
| `JANUS_SMTP_HOST`, `JANUS_SMTP_PORT` | SMTP server for alert and scheduled report email; unset host turns email off. Port defaults to 587 (STARTTLS when the server offers it); 465 uses TLS from the start. |
| `JANUS_SMTP_USER`, `JANUS_SMTP_PASSWORD` | Optional SMTP credentials. |
| `JANUS_SMTP_FROM` | Sender address; defaults to `janus@localhost`. It may carry a display name (`Janus <janus@example.com>`); the mail envelope uses the bare address. Providers such as Amazon SES send only from a domain you have verified with them (with SPF, DKIM and DMARC). Administration → People & Usage → Report delivery → Send test email checks the settings. |
| `JANUS_LICENSE_FILE` | Optional path to a signed license file (otherwise install the key in the UI). A license key is required; the Community key is free at <https://janusedge.com/download#community-key>. |
| `JANUS_OFFLINE` | Disables update checks when set to `true`, and keeps the price catalog refresh off unless `JANUS_PRICE_CATALOG_URL` is set. |
| `JANUS_UPDATE_CHECK` | Opt-in version checking; disabled by default. |
| `JANUS_PRICE_CATALOG_REFRESH` | `daily` or `off`. Unset leaves the opt-in daily refresh of the signed Janus price catalog to Administration → Settings → License & updates (off by default); when set it wins and the setting is locked. |
| `JANUS_PRICE_CATALOG_URL` | Where the refresh downloads the catalog (its signature is at `<url>.sig`); defaults to `https://janusedge.com/pricing/catalog-v2.json`, falling back to `https://janusedge.com/pricing/catalog.json` only when the format 2 file is not published (a URL you set is fetched exactly as given). Point it at your own mirror to price many gateways from one publisher. Format 2 adds token rates per modality (audio, image, video), service tier and location conditions, per-song, per-second-of-audio, per-1,000-searches and per-hour prices, and modifiers; prices a catalog made for a newer Janus holds are skipped, counted and shown in the Price catalog card, and a model whose prices were all skipped is unpriced, never free. |
| `JANUS_PRICE_CATALOG_REQUIRE_SIGNATURE` | Defaults to `true`; `false` accepts an unsigned or edited catalog (environment only, for offline sites). |
| `JANUS_PRICE_CATALOG_KEYS` | Extra trusted Ed25519 public keys for catalogs you sign yourself, base64, comma-separated. `janus-price-catalog` (in `cmd/`) builds, signs and verifies catalogs. |
| `JANUS_PERFORMANCE_MODE` | Business: batch usage writes for the busiest gateways (see below). Defaults to `false`. |
| `JANUS_DB_MAX_CONNS` | PostgreSQL connections per replica; defaults to 25. Keep replicas × this well under the server's `max_connections`. |
| `JANUS_DB_CONNECT_TIMEOUT` | Bound on each new PostgreSQL connection attempt, TLS and sign-in included (a duration such as `5s`, 1s–2m); defaults to 5s, so replicas reach a new primary within seconds after a failover. A `connect_timeout` in `JANUS_DATABASE_URL` or `PGCONNECT_TIMEOUT` takes precedence. While the database is unreachable, callers seen in the last 30 seconds keep working from cached credentials and configuration; anything else gets 503 with `Retry-After` (never 401), and usage writes are retried for up to 45 seconds. |
| `JANUS_SHUTDOWN_DELAY` | How long the gateway keeps serving after SIGTERM with `/readyz` already answering 503 (`"draining": true`), so load balancers stop routing to it before its port closes; defaults to 0 (at most 5m). On Kubernetes with several replicas, about 10s. A second signal ends it early. |
| `JANUS_SHUTDOWN_GRACE` | How long in-flight requests and streams may run after the listener closes; defaults to 30s (at most 1h). The usage writers then get what is left of it, at least 5s, and queued alerts and forwarded audit records at least 3s more. Keep the pod's `terminationGracePeriodSeconds` above delay + grace + 8s (for example 50 for a 10s delay). |
| `JANUS_REPORT_WORKERS` | Report runs this replica executes at once; defaults to 1. `0` means this replica runs no reports (when separate report-worker replicas do). |
| `JANUS_REPORT_MAX_CONCURRENT`, `JANUS_REPORT_SCHEDULE_SLOTS` | Report runs executing at once across every replica (defaults to 2, enforced in the database; set the same value everywhere), and how many of those slots prefer scheduled reports (defaults to 1; at least one slot always stays for reports started by hand). |
| `JANUS_REPORT_RUN_TIMEOUT`, `JANUS_REPORT_EXPORT_TTL` | Longest time one report run may take before it fails (defaults to `10m`; 30s to 24h), and how long a saved report export is kept (defaults to `720h`; 1h to 366 days). |
| `JANUS_REPORT_EXECUTOR` | `planner` (default) splits each report run into resumable time-window chunks with progress and an estimate of the time left; `single` runs each as one query (the previous behavior, for rollback). |
| `GOMEMLIMIT` | Go soft memory limit. Unset, Janus uses 85% of the container memory limit (cgroup v2 `memory.max` or v1 `memory.limit_in_bytes`) when one is set. |
| `JANUS_INSPECT_PROXY_ADDR` | Preview: HTTP CONNECT listener of the inspecting proxy for AI subscription tools (for example `:3128`); empty (default) leaves it off. Requires `JANUS_INSPECT_PROXY_CA_CERT` and `JANUS_INSPECT_PROXY_CA_KEY` (PEM files of an intermediate CA, pathlen:0). Optional: `JANUS_INSPECT_PROXY_CA_ROOT` (root people install, served at `/inspect-proxy/ca.pem`), `JANUS_INSPECT_PROXY_PUBLIC_ADDR` (host:port people put in `HTTPS_PROXY`), `JANUS_INSPECT_PROXY_HOSTS` (sites that are opened and checked), `JANUS_INSPECT_PROXY_UNKNOWN_HOSTS` (`tunnel` or `deny`), `JANUS_INSPECT_PROXY_FAIL_MODE` (`closed` or `open`). Guide: `/docs/admin/subscription-tools` in the app. The Helm chart in this repository does not publish the proxy port or mount the CA files. |
| `JANUS_CHAT_PREVIEW` | **Removed in 2026.11.2.** Janus Chat is on by default and turned on or off in Administration → Chat. The variable is ignored; Janus logs a warning at startup while it is still set, so remove it. |
| `JANUS_CHAT_AUTO_TITLE` | Lets the chat's model name each conversation (a metered `janus-chat-title` request). Defaults to `true`. |
| `JANUS_CHAT_MAX_UPLOAD_BYTES` | Largest chat attachment; defaults to 20 MiB and never exceeds the storage limit. |
| `JANUS_CHAT_SEARCH_SEARXNG_URL` | Address of a SearXNG instance; Chat web search is turned on with it once at startup. |
| `JANUS_STORAGE_MODE` | `database` or `s3` fixes where chat files and troubleshooting captures are kept; unset lets Administration → Settings → General → File storage decide. |
| `JANUS_S3_ENDPOINT`, `JANUS_S3_BUCKET`, `JANUS_S3_ACCESS_KEY_ID`, `JANUS_S3_SECRET_ACCESS_KEY` | Required with `JANUS_STORAGE_MODE=s3`. Optional: `JANUS_S3_REGION` (default `us-east-1`), `JANUS_S3_PATH_STYLE`, `JANUS_S3_PREFIX`, `JANUS_S3_CA_FILE`. Files are encrypted by Janus before upload. |
| `JANUS_STORAGE_MAX_OBJECT_BYTES` | Largest stored file; defaults to 25 MiB. |
| `JANUS_STIG_PROFILE` | Business: `true` puts Janus into its documented configuration for the DISA Application Security and Development STIG and refuses unsafe settings at startup (see below). |
| `JANUS_TLS_CERT_PATH`, `JANUS_TLS_KEY_PATH` | Serve TLS directly with an issued certificate; reloaded when the files change. |
| `JANUS_TLS_SELF_SIGNED`, `JANUS_TLS_REQUIRE` | Generate a self-signed listener certificate shared by every replica; refuse to start unless Janus serves TLS itself. |
| `JANUS_TRUSTED_PROXIES` | Comma-separated addresses or CIDR blocks of proxies whose `X-Forwarded-For` (and smart-card certificate header) Janus trusts. List every proxy between the caller and Janus: the header is read from the right, and the first address that is not listed is the caller. |
| `JANUS_CA_BUNDLE`, `JANUS_CA_DIR`, `JANUS_TRUST_DOD_ROOTS` | Extra certificate authorities for every outbound TLS connection: one PEM file, a directory rescanned every 30 seconds, and the built-in DoD PKI roots (on by default in the FIPS edition). |
| `JANUS_TLS_REVOCATION`, `JANUS_OCSP_RESPONDER` | `soft` or `hard` OCSP/CRL revocation checking of outbound certificates (hard in the STIG profile), and an enclave OCSP responder. |
| `JANUS_WEB_ALLOW_PRIVATE`, `JANUS_WEB_ALLOW_DOMAINS`, `JANUS_WEB_DENY_DOMAINS`, `JANUS_WEB_PROXY`, `JANUS_WEB_TLS_TRUST` | Which web pages chat models may open (all off by default): private networks for offline sites, domain allow/deny lists, a forward proxy for every read, and which certificate authorities those reads trust. |

See the built-in documentation for additional identity, policy, retention,
notification, and operational settings. Never place credentials in source
control or distribute them inside an image.

**Performance mode (Business).** One replica meters several hundred requests
per second in normal mode. `JANUS_PERFORMANCE_MODE=true` raises that by
writing usage in 100 ms batches and committing without waiting for the
database's disk flush. The trade is a bounded loss window: a database crash
can lose about the last 0.5 s of usage records, and a replica killed without a
graceful shutdown up to 100 ms of them. Graceful shutdowns and rollouts lose
nothing. It needs a valid Business or Enterprise license (otherwise the
gateway logs why and runs normally) and is shown on Administration → Settings → System status.

## FIPS edition and STIG profile

The **Janus FIPS edition** is the same source built with the Go Cryptographic
Module v1.0.0 (CMVP certificate #5247) in FIPS 140-3 approved mode. It refuses
to start unless that module is linked with FIPS mode on; `janus --fips-status`
prints the edition, the module and the features it restricts. It needs a
Business, Enterprise or trial license and PostgreSQL (it refuses SQLite).

```bash
docker run --rm ghcr.io/torvanis/janus:2027.1.1-fips --fips-status
make build-fips            # from source: GOFIPS140=v1.0.0, -tags fips
```

With Helm: `--set image.tag=2027.1.1-fips --set image.digest=` (or that
image's digest).

`JANUS_STIG_PROFILE=true` (either edition, Business) applies the documented
configuration for the DISA Application Security and Development STIG: offline,
913-day audit retention, hard revocation checking, the STIG security settings
as a floor, and administrative changes that fail closed when their audit record
cannot be written. Plain HTTP, SQLite, the evaluation sign-in, LDAP
skip-verify, untrusted upstream TLS, phoning home and a shorter audit retention
stop startup with a named error. It is designed to support your ATO; it is a
configuration, not a certification. The in-product documentation
(`/docs`, Administration → FIPS edition and STIG profile) lists every setting.

## Production deployment

- Use PostgreSQL and a tested backup/restore procedure. The default SQLite
  configuration is intended for evaluation and low-scale single-node use.
- Set the correct HTTPS public URL and terminate TLS at a trusted reverse
  proxy, or configure the gateway's TLS certificate and key.
- Restrict first-run setup to an administrator-controlled network until an
  administrator account exists. Configure OIDC completely if using it.
- Persist and protect the encryption key, database, and any configured capture
  storage. Database backups without the corresponding key cannot restore
  encrypted upstream credentials.
- Keep development authentication disabled. Restrict monitoring endpoints and
  configure trusted proxies only for proxies you actually operate.
- Apply the edition's node allowance and use PostgreSQL for multiple replicas.
- Back up before upgrading; retain the prior image digest and configuration.
  Database schema changes can require a restore rather than simply running an
  older executable.

`/healthz` is the liveness endpoint. `/readyz` checks readiness and returns
`{"ready": bool, "degraded": bool, "checks": {...}}`: it answers 503 only when
the database does not answer a ping, the replica is draining for shutdown, or
the replica has been over the license node limit for more than 15 minutes
(`"reason": "license_node_limit"` plus a `message`).
Probe it every 10 s with a 5 s timeout and mark the replica unready after 3
failures (the Helm chart's settings). An identity-provider outage does not
make a replica unready: the IdP is shared by every replica, so failing on it
would remove all of them at once and stop API-token and existing-session
traffic that never needs it. `/readyz` then stays 200 with `"degraded": true`
and `checks.identity_provider.detail = "unreachable"`, `/auth/health` (503) and
the sign-in page report sign-in as unavailable, and each replica logs one
`WARN` when the outage is confirmed and one `INFO` when the IdP is back. A
replica that starts during the outage becomes ready and degraded too, with one
`ERROR` line (`identity provider not reachable at startup`); a wrong
`JANUS_OIDC_PROVIDER_URL` looks the same. A
successful health check does not replace testing administrator sign-in and a
real request through a configured upstream.

## Build from source

Requires Git, Make, Bash, Python **3**, Go **1.26.12**, and Node.js **22**
with npm. The verification suite also requires a C compiler for Go race tests.
These commands target a Unix-like build environment. Dependency versions are
recorded in the Go module files and `web/package-lock.json`.

```sh
git clone https://github.com/torvanis/janus.git
cd janus
git checkout v2027.1.1
make web-deps
make verify
make build
```

Build the web UI before compiling the gateway: the executable embeds the
resulting bundle. Release builds also record their version and release date.
A rebuild must retain its original release date because perpetual licenses
are checked against that date.

## License

Janus Edge is **source-available**, not OSI-approved open-source software. It is
licensed under the [Elastic License 2.0](LICENSE), with the accompanying
[Commercial Terms](COMMERCIAL-TERMS.md).

ELv2 restricts offering the software as a hosted or managed service, removing
or bypassing license-key functionality, and removing licensing notices.
Consult the full terms for the controlling language, edition eligibility,
and paid licensing requirements.

The gateway verifies signed licenses using a public verification key. License
issuance and private signing credentials are not part of this distribution.
Third-party components retain their own licenses; see
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) and [NOTICE](NOTICE).
