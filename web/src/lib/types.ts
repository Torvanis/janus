/** Shapes returned by the Janus application API. */

export interface Totals {
  /**
   * Input tokens: the whole prompt, cached tokens and cache writes included,
   * as providers bill them (every provider). tokens_cached and the cache
   * writes are parts of it; the canonical cache-hit rate is tokens_cached /
   * tokens_in — see cacheHitRate() in lib/cache.ts.
   */
  tokens_in: number;
  tokens_out: number;
  tokens_cached: number;
  /** Summed prompt-cache write tokens (5-minute / 1-hour TTL entries), part of tokens_in. */
  tokens_cache_write_5m: number;
  tokens_cache_write_1h: number;
  cost_nanousd: number;
  request_count: number;
  error_count: number;
  /** Calls Janus made for itself; in tokens and cost, never in request_count or error_count. */
  classifier_runs?: number;
  classifier_cost_nanousd?: number;
}

/** The classifier runs added to a person's requests, for a whole request log. */
export interface ChargedRuns {
  runs: number;
  cost_nanousd: number;
  /** The part that belongs to no request in the log. */
  unlisted_runs: number;
  unlisted_cost_nanousd: number;
}

export interface Breakdown {
  key: string;
  label: string;
  totals: Totals;
}

export interface TimePoint {
  bucket: string;
  totals: Totals;
}

export interface Team {
  listed?: boolean;
  archived_at?: string;
  my_role?: 'member' | 'moderator' | 'leader';
  id: string;
  name: string;
  lead_user_id: string;
  lead_name: string;
  lead_can_edit_quotas: boolean;
  member_count: number;
}

export interface Me {
  id: string;
  email: string;
  name: string;
  /**
   * The EFFECTIVE role. A user promoted through an admin group has admin
   * capability while their stored role stays "user", so gating UI on the
   * stored column hides the admin surface from a real administrator.
   */
  /** The sticky role column, before group promotion is applied. */
  stored_role?: string;
  /** True when admin capability comes from IdP group membership. */
  admin_via_group?: boolean;
  role: 'user' | 'team_lead' | 'admin';
  is_active: boolean;
  timezone: string;
  locale: string;
  groups: string[];
  teams: Team[];
  leads_teams: string[];
  active_team_id?: string;
  active_sessions: number;
  /**
   * Instance-wide feature flags (keyed by store.DefaultFeatureFlags names,
   * e.g. spend_emphasis) surfaced to every signed-in viewer so the UI can
   * adapt — session.tsx derives the default dashboard metric from this map.
   */
  feature_flags: Record<string, boolean>;
  endpoint: string;
  /**
   * True when the deployment runs in local-only mode (JANUS_LOCAL_ONLY):
   * cost tracking is disabled instance-wide, so no cost/spend/pricing
   * surface may render. Optional for wire compatibility with older servers.
   */
  local_only?: boolean;
  /** Personal subscriptions are on for this organization (never offline). */
  /** Administration → Chat has Janus Chat on for this instance. */
  chat_enabled?: boolean;
  /** Janus Chat is available to this person (instance switch and access restriction). */
  chat_available?: boolean;
  /** Why Chat is unavailable, when it is (instance off, not in the allowed groups). */
  chat_unavailable_reason?: string;
  personal_subscriptions?: boolean;
  /** Set while an administrator records prompts or answers that may include this person's; until is null without an end. */
  content_capture?: { until: string | null } | null;
  /** The inspecting proxy is on, so the "Connect a subscription tool" page is offered. */
  inspect_proxy?: boolean;
  /** Coding tools sent built-in checks in the last 30 days, so "Connect a tool" explains JANUS_API_KEY. */
  tool_checks?: boolean;
  /**
   * License banner state. edition community|business|enterprise; status
   * valid|expiring|grace|expired|invalid; restricted true when creating
   * new items is blocked. Optional for wire compatibility with older servers.
   */
  license?: LicenseSummary;
  /** The caller's session limits (absent for token callers and older servers). */
  session?: { idle_timeout_seconds?: number; ends_at?: string };
  /** Signed in with a temporary or expired password: only changing it and signing out work. */
  password_change_required?: boolean;
  /** Rules local passwords must meet. */
  password_policy?: PasswordPolicy;
}

export interface PasswordPolicy {
  min_length: number;
  require_upper: boolean;
  require_lower: boolean;
  require_digit: boolean;
  require_special: boolean;
  min_changed_chars: number;
  history: number;
  min_age_hours: number;
  max_age_days: number;
}

export interface RenewalNotice {
  suppress_expiring: boolean;
  reason: string;
  fresh_until?: string;
}

export interface LicenseSync {
  enabled: boolean;
  has_token: boolean;
  enabled_managed?: boolean;
  token_managed?: boolean;
  mode: 'manual' | 'online' | 'offline' | 'file';
  health: 'never' | 'healthy' | 'stale' | 'error' | 'disabled';
  last_attempt_at?: string;
  last_success_at?: string;
  fresh_until?: string;
  error_code?: string;
  subscription?: {
    schema_version: number;
    status: string;
    auto_renew: boolean;
    cancel_at_period_end: boolean;
    paid_through?: string | null;
    fresh_until?: string;
  };
}

export interface LicenseSyncPut {
  enabled?: boolean;
  token?: string;
  clear_token?: boolean;
}

export interface LicenseSummary {
  renewal_notice?: RenewalNotice;
  edition: 'community' | 'business' | 'enterprise';
  status: LicenseStatus;
  restricted: boolean;
  features: string[];
  /** Set when no key is installed: where to get the free Community key. */
  community_key_url?: string;
  expires_at?: string;
  grace_until?: string;
}

export interface LicenseClaims {
  key_id: string;
  license_id: string;
  org: string;
  issued_to: string;
  edition: string;
  seats: number;
  nodes: number;
  site?: string;
  features: string[];
  issued: string;
  exp?: string;
  grace_days: number;
  term: 'subscription' | 'trial' | 'perpetual';
  maintenance_until?: string;
  offline?: boolean;
  notes?: string;
}

/** `unlicensed` = no key installed at all: restricted like `expired`. */
export type LicenseStatus = 'valid' | 'expiring' | 'grace' | 'expired' | 'invalid' | 'unlicensed';

/** This replica's standing against the license node limit. */
export interface LicenseNodeStatus {
  limit: number;
  live: number;
  rank: number;
  licensed: boolean;
  refusing: boolean;
  outside_since?: string;
  refuse_at?: string;
  message?: string;
}

export interface LicenseState {
  installed: boolean;
  source?: 'file' | 'database';
  edition: 'community' | 'business' | 'enterprise';
  status: LicenseStatus;
  error?: string;
  claims?: LicenseClaims;
  seats: number;
  nodes: number;
  features: string[];
  clock_skew?: boolean;
  checked_at: string;
  expires_at?: string;
  grace_until?: string;
}

export interface LicenseDocument {
  renewal_notice?: RenewalNotice;
  license_sync?: LicenseSync;
  license: LicenseState;
  seats_used: number;
  nodes_live: number;
  /** This replica against the node limit (older gateways omit it). */
  node?: LicenseNodeStatus;
  /** Where to get the free Community key. */
  community_key_url?: string;
  seat_window: string;
  instance_id: string;
  file?: string;
  version: string;
  build_date?: string;
  portal_url: string;
  /** Cached result of the opt-in daily version check (JANUS_UPDATE_CHECK). */
  update: UpdateCheck;
}

export interface UpdateCheck {
  enabled: boolean;
  offline: boolean;
  checked_at?: string;
  error?: string;
  current: string;
  latest?: string;
  published?: string;
  notes_url?: string;
  advisory?: string;
  min_supported?: string;
  update_available: boolean;
  unsupported: boolean;
}

export interface ApiToken {
  team_id?: string;
  /**
   * 30-day usage, returned by GET /api/v1/tokens. Optional so a cached or
   * older payload still renders — the UI shows 0 rather than breaking.
   */
  requests_30d?: number;
  tokens_in_30d?: number;
  tokens_out_30d?: number;
  errors_30d?: number;
  spend_30d_usd?: number;
  top_model_30d?: string;
  model_count_30d?: number;
  id: string;
  user_id: string;
  prefix: string;
  description: string;
  created_at: string;
  /** RFC 3339 timestamp of last use; empty string when never used. */
  last_used_at: string;
  /**
   * RFC 3339 revocation timestamp; empty string while the token is active.
   * Always test via {@link isTokenRevoked} rather than raw truthiness.
   */
  revoked_at: string; // '' while active — never render badges from raw truthiness
}

/**
 * True when a token has been revoked. The gateway serializes `revoked_at` as
 * an empty string for active tokens, but older builds leaked Go's zero time
 * ("0001-01-01T00:00:00Z") — a truthy string that made every active token
 * render with a "revoked" badge. Guarding the prefix here keeps the UI
 * correct against any gateway that still emits the raw zero value.
 */
export function isTokenRevoked(token: Pick<ApiToken, 'revoked_at'>): boolean {
  return Boolean(token.revoked_at) && !token.revoked_at.startsWith('0001-01-01');
}

/** Revoked tokens older than this are hidden from the tokens list by default. */
export const OLD_REVOKED_DAYS = 7;

/**
 * True when a token was revoked more than {@link OLD_REVOKED_DAYS} days before
 * `now`. An unparseable timestamp counts as recent, so a token is never hidden
 * because of a bad date.
 */
export function isLongRevoked(token: Pick<ApiToken, 'revoked_at'>, now: number = Date.now()): boolean {
  if (!isTokenRevoked(token)) return false;
  const revokedAt = Date.parse(token.revoked_at);
  return Number.isFinite(revokedAt) && now - revokedAt > OLD_REVOKED_DAYS * 24 * 60 * 60 * 1000;
}

export type MetadataSource = 'admin' | 'upstream' | 'reference' | 'unknown';
/**
 * Where a value comes from, for display (server: store.SourceDetail): the
 * label ("Admin override", "Provider API", "Janus price catalog 2026.11.16.1",
 * "… (default for tts)") and, for catalog values, the page and date read.
 */
export interface MetadataSourceDetail {
  label: string;
  kind?: 'model' | 'default';
  type?: string;
  url?: string;
  /** The day the price was read (catalog page, or the provider's API at the last discovery). */
  read_at?: string;
  /** Administrator prices: the day it was last set. */
  set_at?: string;
}
export interface ModelMetadataField {
  value: number | null;
  source: MetadataSource;
  /** Absent on older servers and for unknown values. */
  source_detail?: MetadataSourceDetail;
  override: number | null;
  automatic_value: number | null;
  automatic_source: MetadataSource;
  automatic_detail?: MetadataSourceDetail;
}
/**
 * A model's last-7-day figures (server: store.ModelActivity). Jobs exclude
 * gateway refusals; speed is output tokens ÷ time after the first token over
 * successful streamed answers of 16+ tokens, so tiny replies and errors do not
 * skew it.
 */
export interface ModelActivity {
  jobs_per_day_7d: number;
  jobs_per_day_prev_7d: number;
  /** up/down: ±10% or more vs the previous 7 days; new: no traffic before. */
  jobs_trend: 'up' | 'down' | 'flat' | 'new';
  jobs_change_percent: number;
  /** 0 when no request qualified. */
  tokens_per_second_7d: number;
  speed_samples_7d: number;
}

/** One model's line on the admin Overview performance charts. */
export interface ModelPerformance {
  key: string;
  model_name: string;
  upstream_id?: string;
  /** Shown in the legend only when two plotted models share a name. */
  upstream_name?: string;
  requests: number;
  avg_concurrency: number;
  tokens_per_second: number;
  avg_input_tokens: number;
  concurrency: number[];
  /** null where the bucket had nothing to measure (a gap, not a zero). */
  tokens_per_second_series: (number | null)[];
  input_tokens_series: (number | null)[];
  /**
   * Response figures; absent from servers older than this UI. Averages are
   * null when nothing qualified. Time to first token counts successful
   * streamed requests only.
   */
  avg_ttft_ms?: number | null;
  ttft_ms_series?: (number | null)[];
  avg_output_tokens?: number | null;
  output_tokens_series?: (number | null)[];
  /** False when the model reported no prompt-cache use: show "not reported", never 0%. */
  cache_reported?: boolean;
  /** Cached input ÷ all input, token-weighted, 0..1. */
  cache_hit_rate?: number | null;
  cache_hit_rate_series?: (number | null)[];
}

/** A model with traffic in the range, offered in the Overview's model picker. */
export interface ModelPerformanceChoice {
  key: string;
  model_name: string;
  upstream_name?: string;
  requests: number;
}

export interface ModelPerformanceSeries {
  buckets: string[];
  bucket_seconds: number;
  models: ModelPerformance[];
  /** Every model with traffic in the range, most requests first. Absent from older servers. */
  available?: ModelPerformanceChoice[];
}

/** GET /api/v1/models/{id}/performance: one model's last seven days, org-wide aggregates. */
export interface ModelPerformanceSummary {
  model_id: string;
  days: number;
  buckets: string[];
  bucket_seconds: number;
  requests: number;
  avg_ttft_ms: number | null;
  ttft_samples: number;
  ttft_ms_series: (number | null)[];
  avg_output_tokens: number | null;
  output_tokens_series: (number | null)[];
  cache_reported: boolean;
  cache_hit_rate: number | null;
  cache_hit_rate_series: (number | null)[];
}

/**
 * A model from the caller's own connected plan (GET /api/v1/models
 * personal_models): my/<provider>/<model>, billed to their plan.
 */
export interface PersonalCatalogModel {
  id: string;
  owned_by: string;
  janus?: {
    native_name?: string;
    /** What the plan model does (chat, image, video…), guessed from its id. */
    modalities?: string[];
    reasoning_efforts?: string[];
    /** How Chat turns thinking off for it, when it can. */
    thinking_off?: string;
    /** The value in force per capability, with its source (default, provider, probe, admin). */
    capabilities?: Record<string, import('./capabilities').CapabilityResolved>;
    personal_subscription?: { provider: string; subscription_id: string };
  };
}

export interface Model {
  metadata?: Record<string, ModelMetadataField>;
  /** The capability values in force, by key (lib/capabilities.ts). Absent on older servers. */
  capabilities?: Record<string, import('./capabilities').CapabilityResolved>;
  capability_probe?: import('./capabilities').CapabilityProbeRun | null;
  /**
   * How Janus turns this model's thinking off: the switch it sends, 'never'
   * when the model always thinks, absent when not known. The proxy acts on
   * the same answer.
   */
  thinking_off?: string;
  metadata_warnings?: string[];
  /** Admin list only: the provider quotes each call's cost, which is then the call's cost. */
  cost_quoted?: boolean;
  /**
   * Keep aligned to the Janus price catalog: no administrator prices, and
   * the prices follow the catalog (provider API prices still apply over it).
   */
  catalog_aligned?: boolean;
  /** The model's own billing conditions, overriding its upstream's per condition. */
  billing_conditions?: Record<string, string>;
  id: string;
  upstream_id: string;
  upstream_name: string;
  adapter_type: string;
  /** Native upstream model name — the stable identifier the provider knows. */
  name: string;
  /** Admin-set alias shown to users. Empty string when never renamed. */
  display_name: string;
  status: 'enabled' | 'disabled' | 'pending_approval' | 'stale';
  modalities: string[];
  rate_in_nanousd: number;
  rate_out_nanousd: number;
  rate_cached_nanousd: number;
  /** Prompt-cache write rates (5-minute / 1-hour TTL entries), nano-USD per MTok. */
  rate_cache_write_5m_nanousd: number;
  rate_cache_write_1h_nanousd: number;
  /** Context window size in tokens. 0 means unknown — render a placeholder, not a number. */
  context_window: number;
  /** Zero time (0001-01-01…) means the model has never been priced. */
  rate_effective_from: string;
  discovered_at: string;
  grant_count: number;
  grant_source?: string;
  /**
   * Live health, resolved by the gateway at read time (GET /api/v1/models
   * only; the admin list and the OpenAI-compatible /v1/models omit it, hence
   * optional). request_count_10m counts requests that reached or tried to
   * reach the upstream in the trailing 10 minutes; error_count_10m the
   * upstream-attributable failures (5xx / upstream.* codes) among them.
   */
  request_count_10m?: number;
  error_count_10m?: number;
  /** error_count_10m / request_count_10m × 100, one decimal; 0 with no traffic. */
  error_rate_percent?: number;
  /** Mirrors the admin Upstreams page: did the owning upstream's last probe succeed? */
  upstream_reachable?: boolean;
  /** Go zero time (0001-01-01…) when the upstream has never been probed. */
  upstream_last_check_at?: string;
  upstream_last_error?: string;
  upstream_last_latency_ms?: number;
  /** Gateway-derived verdict; see modelHealth() for the client-side fallback. */
  health?: ModelHealth;
  /** 7-day jobs/day trend and generation speed (web catalog only). */
  activity?: ModelActivity;
  /** Security gateway: 'text_classification' when the model is reserved as a classifier. Absent/empty otherwise. */
  classifier_role?: string;
}

/** Health verdict the gateway attaches to catalog models. */
export type ModelHealth = 'healthy' | 'degraded' | 'down' | 'unknown';

/**
 * The health verdict for a model. Prefers the gateway's own `health` field and
 * derives the same verdict from the raw fields for older gateways that send
 * the rollup without it; a response with no health data at all is "unknown".
 */
export function modelHealth(model: Model): ModelHealth {
  if (model.health) return model.health;
  if (model.upstream_reachable === undefined && model.request_count_10m === undefined) return 'unknown';
  const probed = Boolean(model.upstream_last_check_at) && !model.upstream_last_check_at!.startsWith('0001-01-01');
  const requests = model.request_count_10m ?? 0;
  const errors = model.error_count_10m ?? 0;
  const rate = model.error_rate_percent ?? (requests > 0 ? (errors / requests) * 100 : 0);
  if (probed && !model.upstream_reachable) return 'down';
  if (requests >= 3 && errors >= requests) return 'down';
  if (requests > 0 && rate >= 10) return 'degraded';
  if (!probed && requests === 0) return 'unknown';
  return 'healthy';
}

/** True when the model cannot be expected to serve a request right now. */
export function isModelDown(model: Model): boolean {
  return modelHealth(model) === 'down';
}

/**
 * The name users see for a model: the admin-set display name when one is set,
 * otherwise the native upstream name. Mirrors the gateway's Model.PublicName().
 */
export function publicModelName(model: Pick<Model, 'name' | 'display_name'>): string {
  return model.display_name || model.name;
}

/** True when an admin alias is in force and differs from the upstream name. */
export function isRenamedModel(model: Pick<Model, 'name' | 'display_name'>): boolean {
  return Boolean(model.display_name) && model.display_name !== model.name;
}

/** Mirrors maxModelDisplayNameLength in the gateway's admin API. */
export const MAX_MODEL_DISPLAY_NAME = 200;

export interface UsageEvent {
  /** Recorded attribution, independent of current token affinity. */
  team_ids?: string;
  team_names?: string[];
  id: string;
  created_at: string;
  /**
   * Set (admin request log only) when troubleshooting mode captured this
   * request's payloads, so a download can be offered for the row.
   */
  has_capture?: boolean;
  /**
   * How long this request waited on classifiers before it was forwarded
   * (Security Gateway guards in parallel, plus an inline Usage insights
   * label), and how many classifier requests that took.
   */
  classifier_ms?: number;
  classifier_calls?: number;
  /** Set when the request named a managed model or an auto-routing router. */
  managed_model_id?: string;
  /** Auto-routing: how the router chose (matched:<route>, sticky, no_match, timeout, …). */
  route_reason?: string;
  /** Inline Usage insights label ("coding/rust"). */
  classification?: string;
  /** Admin request log: how Usage insights labeled the request (inline or background). */
  classification_tag?: ClassificationTag;
  secgw_action?: string;
  secgw_violations?: number;
  user_id: string;
  token_id: string;
  /**
   * Set when the request came from a service token rather than a person. Such
   * an event deliberately carries an EMPTY user_id — that emptiness is what
   * keeps integration traffic out of people-oriented reports — so any UI that
   * resolves only user fields will render it as "unknown". Check these first.
   */
  service_token_id?: string;
  /** Resolved at read time for the admin request log; never persisted. */
  service_token_name?: string;
  /**
   * The calling application (agent harness, IDE plugin, app) when it
   * identifies itself via an attribution header. Empty when it does not:
   * client_user_agent only ever names the SDK.
   */
  client_app?: string;
  model: string;
  /** The managed model or router name the caller asked for, when different from model. */
  requested_model_name?: string;
  /** Upstream that quoted this request's cost (token_accounting_method 'upstream_reported_cost'). */
  cost_quoted_by?: string;
  endpoint_path: string;
  http_method: string;
  modality: string;
  streaming: boolean;
  request_bytes: number;
  response_bytes: number;
  tokens_in: number;
  tokens_out: number;
  tokens_cached: number;
  /** Prompt-cache write token counts (5-minute / 1-hour TTL entries). */
  tokens_cache_write_5m: number;
  tokens_cache_write_1h: number;
  /**
   * Where the metering figures came from: 'upstream_reported' (token counts
   * priced by the rate card), 'upstream_reported_cost' (provider gave the
   * exact cost, e.g. X.ai cost_in_usd_ticks), 'byte_count_fallback' (text
   * response without usage, ~bytes/4), 'unmetered_modality' (media response
   * without usage — a configuration gap, recorded at zero), 'request_measured'
   * (billed by a measured unit and its price line), 'measured_unpriced'
   * (measured, but the model has no price line for the unit),
   * 'billed_on_result' (a provider job billed when its result is fetched),
   * 'not_billable' (error response or a job status check, never costed).
   */
  token_accounting_method: string;
  /** What a request billed by a unit used: 'image', 'video_second', 'character', … */
  billed_unit?: string;
  billed_quantity?: number;
  /** The price line that priced it. */
  billed_line?: string;
  /** What was billed beyond plain text tokens (modality parts, conditions, searches). */
  billing_detail?: BillingDetail;
  cost_nanousd: number;
  /**
   * Janus's own price for a call whose cost the provider quoted (the quote
   * is cost_nanousd). Absent on every other call. 0 = Janus has no price
   * for it.
   */
  estimated_cost_nanousd?: number;
  /** Classifier runs whose cost was added to this request, in a person's own log; never part of cost_nanousd. */
  classifier_runs?: number;
  classifier_cost_nanousd?: number;
  finish_reason: string;
  http_status: number;
  latency_ms: number;
  ttfb_ms: number;
  /** Tokens per second as returned in the X-Janus-*Per-Second headers. */
  tokens_in_per_second?: number;
  tokens_out_per_second?: number;
  /** 'upstream' when the provider measured it, 'calculated' when the gateway derived it, '' when unknown. */
  throughput_source?: string;
  /** Failure mode that sent a managed-model request to its fallback (model is then the fallback); absent when the target served. */
  fallback_reason?: string;
  /** How Janus fitted the requested reasoning effort, e.g. "medium->omitted". */
  reasoning_adjustment?: string;
  /** Why a pooled alias sent the request to the member that served. */
  pool_reason?: string;
  pool_attempts?: number;
  client_user_agent: string;
  client_ip: string;
  x_forwarded_for: string;
  error_code: string;
  quota_violated: boolean;
  request_id: string;
  /**
   * Owning user's identity, present only on admin cross-user queries
   * (scope=all / user_id overrides on /api/v1/requests). Resolved at read
   * time from the account table; absent on user-scoped responses.
   */
  user_email?: string;
  user_name?: string;
}

export interface RateLimitRule {
  id: string;
  subject_type: string;
  subject_id: string;
  subject_name: string;
  endpoint: string;
  requests_per_minute: number;
  created_at: string;
}

export type QuotaUnit = 'usd' | 'count' | 'minutes';

/** A metric a quota can measure, as the quota APIs offer it. */
export interface QuotaMetricOption {
  value: string;
  label: string;
  /** Heading the option is listed under (Pictures, Video, Sound, ...). */
  group?: string;
  unit?: QuotaUnit;
}

export interface QuotaStatus {
  id: string;
  metric: string;
  metric_label: string;
  window: string;
  window_label: string;
  subject_type: string;
  subject_name: string;
  model_name: string;
  breach_behavior: string;
  limit_value: number;
  current_value: number;
  limit_display: number;
  current_display: number;
  /** usd: values in nano-USD; minutes: values in seconds (display in minutes). */
  unit: QuotaUnit;
  /** Set on media quotas: image, video, sound or transcription. */
  media_kind?: string;
  percent: number;
  at_risk: boolean;
  breached: boolean;
  reset_at: string;
  alert_thresholds: number[];
  alert_thresholds_custom: boolean;
}

/** One priced part of a request's tokens (usage.TokenCharge). */
export interface TokenCharge {
  modality: 'text' | 'audio' | 'image' | 'video' | string;
  kind: 'in' | 'out' | 'cached' | 'cache_write_5m' | 'cache_write_1h' | string;
  tokens: number;
  /** nano-USD per million tokens. */
  rate_nanousd: number;
  line: string;
}

/** What a request was billed for beyond its token totals (usage_event.billing_detail). */
export interface BillingDetail {
  conditions?: Record<string, string>;
  /** 'response' | 'upstream' | 'model' per condition. */
  condition_sources?: Record<string, string>;
  tokens?: TokenCharge[];
  searches?: number;
  search_cost_nanousd?: number;
  /** The line that priced the searches, 'provider' for the provider's own fee, absent when unpriced. */
  search_line?: string;
  /** Requests billed at the model's price per request, what that came to and its line. */
  requests?: number;
  request_cost_nanousd?: number;
  request_line?: string;
  /** What a live voice call was; absent for anything else. */
  voice?: VoiceDetail;
}

export interface VoiceDetail {
  call_seconds: number;
  /** Session length a duration-billed model charges for. */
  billed_seconds?: number;
  /** Who measured it: the provider's closing total, or Janus's clock. */
  seconds_from?: 'provider' | 'janus' | string;
  responses?: number;
  /** Answers that began but whose usage the provider never reported. */
  unreported?: number;
  /** Text messages the provider bills one by one. */
  messages?: number;
  messages_cost_nanousd?: number;
  messages_unpriced?: boolean;
  /** The provider ran tools it may bill and does not report. */
  unreported_tools?: boolean;
  transcription?: {
    model: string;
    tokens_in?: number;
    tokens_out?: number;
    seconds?: number;
    cost_nanousd: number;
    unpriced?: boolean;
  }[];
}

export interface Upstream {
  id: string;
  name: string;
  adapter_type: string;
  base_url: string;
  api_key_mask: string;
  has_api_key: boolean;
  enabled: boolean;
  last_check_at: string;
  last_error: string;
  last_latency_ms: number;
  model_count: number;
  created_at: string;
  /** Skip TLS certificate verification for this upstream (refused by FIPS/STIG). */
  allow_untrusted_tls?: boolean;
  /**
   * How this account is billed when responses cannot say so ({tier: 'private'},
   * {geo: 'us'}): the model's prices for that tier or region apply.
   */
  billing_conditions?: Record<string, string>;
}

export interface Grant {
  id: string;
  model_id: string;
  /** Whether model_id names a real catalog model or a managed alias. */
  model_kind: 'model' | 'managed';
  model_name: string;
  /** Upstream serving the granted model; absent for managed aliases. */
  upstream_name?: string;
  grantee_type: 'user' | 'group' | 'all_users' | 'service_token' | 'all_service_tokens' | 'team' | 'all_teams';
  grantee_id: string;
  grantee_name: string;
  created_at: string;
  /** How this grant names the model in the Janus Chat picker (optional). */
  chat_name?: string;
  chat_description?: string;
}

/** Lifecycle state of a service credential, computed server-side. */
type ServiceTokenStatus = 'active' | 'revoked' | 'expired';

/**
 * A credential that authenticates a non-human integration.
 *
 * Service tokens belong to no user. Their usage is attributed to `name` the way
 * a person's usage is attributed to their identity, and it counts toward
 * org-wide reporting — but never appears in user-oriented reports such as top
 * users. They reach the /v1 inference API only.
 *
 * The optional timestamps are empty strings (not the RFC 3339 zero time) when
 * unset, so they can be treated as falsy.
 */
interface ServiceToken {
  id: string;
  name: string;
  description: string;
  prefix: string;
  created_by_user_id: string;
  created_by_label?: string;
  created_at: string;
  last_used_at: string;
  /** Empty when the credential never expires. */
  expires_at: string;
  /** Empty while the credential is active. */
  revoked_at: string;
  status: ServiceTokenStatus;
  grant_count: number;
}

/**
 * Failure modes that can send a managed model's traffic to its fallback.
 * Mirrors store.FallbackTrigger* on the server; ALL_FALLBACK_TRIGGERS is the
 * display order.
 */
export type FallbackTrigger = 'target_unavailable' | 'upstream_unreachable' | 'model_down' | 'model_degraded';
export const ALL_FALLBACK_TRIGGERS: FallbackTrigger[] = [
  'target_unavailable',
  'upstream_unreachable',
  'model_down',
  'model_degraded',
];
/** What the server applies when a fallback is set and no triggers are chosen. */
export const DEFAULT_FALLBACK_TRIGGERS: FallbackTrigger[] = ['target_unavailable', 'upstream_unreachable', 'model_down'];

/** Load-balancing policy of a managed-model pool (mirrors store.PoolPolicy*). */
export type PoolPolicy = 'failover' | 'round_robin' | 'least_loaded' | 'context';
export const POOL_POLICIES: PoolPolicy[] = ['failover', 'round_robin', 'least_loaded', 'context'];
/** Session affinity mode (mirrors store.PoolAffinity*). */
export type PoolAffinity = 'bounded' | 'strict' | 'off';
export const POOL_AFFINITIES: PoolAffinity[] = ['bounded', 'strict', 'off'];

export interface PoolMember {
  model_id: string;
  weight: number;
  priority: number;
  enabled: boolean;
  /** Context tokens the member holds at once; 0 = read from the server. */
  context_capacity: number;
  position?: number;
  model_name?: string;
  public_name?: string;
  model_status?: string;
  upstream_id?: string;
  upstream_name?: string;
  adapter_type?: string;
  context_window?: number;
  missing?: boolean;
}

export interface ManagedModelPool {
  policy: PoolPolicy;
  affinity: PoolAffinity;
  spill_pct: number;
  members: PoolMember[];
}

export type PoolMemberState = 'serving' | 'ejected' | 'probe_failing' | 'disabled' | 'unwatched';

export interface PoolMemberHealth {
  model_id: string;
  public_name: string;
  upstream_name: string;
  enabled: boolean;
  state: PoolMemberState;
  load: 'live' | 'estimated';
  engine?: string;
  running: number;
  waiting: number;
  in_flight: number;
  kv_usage: number;
  context_used: number;
  context_capacity: number;
  prefix_hit_rate?: number;
  probed_at?: string;
  probe_error?: string;
  ejected_until?: string;
  ejected_reason?: string;
}

/**
 * An admin-defined stable alias for a real catalog model.
 *
 * The indirection is deliberately transparent: the resolved target travels with
 * every response so the UI can tell a user exactly what they are talking to.
 * Reporting always reflects `target_*`, never the alias.
 */
export interface ManagedModel {
  id: string;
  name: string;
  description: string;
  /** alias (one model or a pool) or router (Auto-routing picks per request). */
  kind?: 'alias' | 'router';
  status: 'enabled' | 'disabled';
  target_model_id: string;
  target_model_name: string;
  target_display_name?: string;
  /** What the alias resolves to right now, as a user would see it named. */
  target_public_name: string;
  target_status: string;
  target_upstream_id: string;
  target_upstream_name: string;
  modalities: string[];
  context_window: number;
  /** True when the alias is enabled AND its target can actually serve. */
  servable: boolean;
  /** The current target's 7-day figures (web catalog only). */
  activity?: ModelActivity;
  /** True when the target is missing or not enabled — needs admin repair. */
  broken: boolean;
  broken_reason?: string;
  /**
   * Optional automatic fallback: a real catalog model (never another alias)
   * served when the target is unavailable for one of `fallback_triggers`.
   * Empty when none is configured.
   */
  fallback_model_id: string;
  fallback_triggers: FallbackTrigger[];
  fallback_model_name?: string;
  fallback_public_name?: string;
  fallback_status?: string;
  fallback_upstream_id?: string;
  fallback_upstream_name?: string;
  /** The configured fallback is itself missing or disabled. */
  fallback_broken: boolean;
  fallback_broken_reason?: string;
  /** Balancing configuration; every alias has at least one member. */
  pool?: ManagedModelPool;
  grant_count: number;
  created_by_user_id: string;
  created_at: string;
  updated_at: string;
  grant_source?: string;
}

/**
 * A row of the admin service-tokens table.
 *
 * Extends the bare credential with the same 30-day usage aggregate the people
 * table carries, because the operational questions are the same and a service
 * token has no human owner to ask.
 */
export interface ServiceTokenRow extends ServiceToken {
  spend_30d_usd: number;
  requests_30d: number;
  tokens_in_30d: number;
  tokens_out_30d: number;
  errors_30d: number;
  /** Most-used underlying model over the window; empty when unused. */
  top_model_30d: string;
  model_count_30d: number;
}

/**
 * A row of the admin managed-models table.
 *
 * Usage here is keyed on the alias the caller actually requested, not on the
 * underlying model — the only place that distinction is reported, so an admin
 * can judge alias adoption before repointing or deleting one.
 */
export interface ManagedModelRow extends ManagedModel {
  spend_30d_usd: number;
  requests_30d: number;
  tokens_in_30d: number;
  tokens_out_30d: number;
  errors_30d: number;
  /** Distinct people + service tokens that called the alias in the window. */
  distinct_principals_30d: number;
}

export interface AdminUserRow {
  id: string;
  email: string;
  name: string;
  role: string;
  is_active: boolean;
  created_at: string;
  last_login_at: string;
  groups: string[];
  spend_30d_usd: number;
  requests_30d: number;
  /** Output tokens produced by this user in the trailing 30 days. */
  tokens_out_30d: number;
  /** Set on a deleted account: its content is held until then, then deleted. */
  held_until?: string;
  /** Set once a deleted account's content has been deleted. */
  content_purged_at?: string;
}

/** Payload of GET /api/v1/admin/users/{id} — the People detail drawer. */
export interface AdminUserDetail {
  user: AdminUserRow;
  groups: string[];
  teams: Team[];
  /** UPN or DoD ID number a CAC/PIV certificate is matched by ("" = none). */
  smart_card_identity?: string;
  effective_grants: Array<{ model: string; upstream: string; source: string; status: string }>;
  tokens: Array<{ id: string; description: string; prefix: string; revoked_at: string }>;
  quotas: Array<{ id: string; metric_label: string; window_label: string; percent: number }>;
  recent_requests: Array<{
    team_ids?: string;
    team_names?: string[];
    id: string;
    model: string;
    http_status: number;
    created_at: string;
    cost_nanousd: number;
    token_accounting_method: string;
    latency_ms: number;
    tokens_in: number;
    tokens_out: number;
  }>;
  /** Resolved ?range= label the usage series covers (defaults to month). */
  usage_range: string;
  /** Per-user usage buckets for the drawer graph, scoped to this user only. */
  usage_series: TimePoint[];
  /** Window totals matching usage_series. */
  usage_totals: Totals;
}

export interface Group {
  id: string;
  name: string;
  from_idp: boolean;
  member_count: number;
  /** AI tools signed in with a vendor plan, through the inspecting proxy. */
  subscription_tools?: 'allow' | 'block';
}

export interface RuleClause {
  type: string;
  pattern: string;
  header?: string;
  negate?: boolean;
}

export interface BlockingRule {
  id: string;
  name: string;
  combinator: string;
  reason: string;
  enabled: boolean;
  clauses: RuleClause[];
  hit_count: number;
  last_hit_at: string;
  created_at: string;
}

export interface AlertRule {
  id: string;
  trigger: string;
  severity: string;
  channels: string[];
  webhook_url: string;
  enabled: boolean;
  created_at: string;
}

export interface AuditEntry {
  id: string;
  actor_user_id: string;
  actor_label: string;
  action: string;
  resource_type: string;
  resource_id: string;
  old_value: string;
  new_value: string;
  /** Client address (sign-in, access and HTTP-made changes). */
  source_ip?: string;
  /** success or failure ("" on older rows = success). */
  outcome?: string;
  created_at: string;
}

export interface Notification {
  id: string;
  severity: string;
  title: string;
  body: string;
  read_at: string;
  created_at: string;
}

export interface PersonalDashboard {
  range: string;
  start: string;
  end: string;
  totals: Totals;
  per_model: Breakdown[];
  per_modality: Breakdown[];
  per_token: Breakdown[];
  series: TimePoint[];
  recent_requests: UsageEvent[];
}

/**
 * One recent completed request, as returned for the ambient layer. Carries no
 * model, user, or token identity — only what the animation needs.
 */
interface RecentJob {
  at: string;
  tokens_out: number;
  error: boolean;
}

export interface GlobalDashboard {
  top_models: Breakdown[];
  /** Newest-first recent requests; each becomes one shooting star. */
  recent_jobs?: RecentJob[];
  totals_30d: Totals;
  active_users_15m: number;
  series: TimePoint[];
  new_models: Model[];
  leaderboards_enabled: boolean;
  /** Leaderboard entries, server-ranked by output-token volume (tokens_out DESC). */
  top_users?: Breakdown[];
  /** Leaderboard entries, server-ranked by output-token volume (tokens_out DESC). */
  top_teams?: Breakdown[];
}

/** One feature the Janus FIPS edition switches off, with what to use instead. */
export interface FIPSRestriction {
  feature: string;
  description: string;
  alternative: string;
}

/** GET /api/v1/admin/system/status → cryptography. */
export interface SystemCryptography {
  edition: 'default' | 'fips';
  fips140_enabled: boolean;
  fips140_enforced: boolean;
  /** Linked Go Cryptographic Module version; "latest" outside the FIPS edition. */
  module_version: string;
  validated_module: boolean;
  cmvp_certificate?: string;
  restricted_features: FIPSRestriction[];
  /** FIPS edition only: local accounts holding credentials it cannot use. */
  legacy_credentials?: { bcrypt_passwords: number; bcrypt_recovery_codes: number; sha1_totp: number };
  /** Outbound certificate revocation checking (JANUS_TLS_REVOCATION). */
  tls_revocation?: {
    mode: 'off' | 'soft' | 'hard';
    ocsp_responder?: string;
    good: number;
    revoked: number;
    unavailable: number;
    no_source: number;
    cache_hits: number;
    last_error?: string;
  };
  /** True when JANUS_STIG_PROFILE=true. */
  stig_profile?: boolean;
  /** FIPS edition or STIG profile: the Business license the startup check required. */
  edition_license?: { required: 'business'; ok: boolean; edition: string; status: string };
}

export interface SystemStatus {
  database: {
    ok: boolean;
    engine: string;
    migrations: string[];
    /** Which engine the gateway is running on. */
    backend: 'sqlite' | 'postgres';
    /** Credential-free location: a file path (sqlite) or host:port/dbname (postgres). Never a DSN. */
    location: string;
    /** True when JANUS_DATABASE_URL was unset and the built-in sqlite default is in force. */
    defaulted: boolean;
  };
  identity_provider: { ok: boolean; provider: string; dev_auth: boolean };
  quota_ledger: { ok: boolean; mode: string };
  email: { ok: boolean; detail: string };
  telemetry: { prometheus: string };
  upstreams: Array<{
    id: string;
    name: string;
    adapter_type: string;
    enabled: boolean;
    reachable: boolean;
    last_check_at: string;
    last_error: string;
    latency_ms: number;
    model_count: number;
  }>;
  discovery: { last_run_at: string; interval_minutes: number; interval: DiscoveryInterval };
  /**
   * How the last window_days of successful requests were metered. ok is false
   * when any media response was recorded unmetered — the upstream returned no
   * usage the adapter could read — which is a configuration gap listed per
   * model in summary.gaps.
   */
  metering: MeteringHealth;
  retention: { usage_days: number; audit_days: number; purge_at_utc: string };
  build: { version: string; sha: string; started_at: string; uptime_seconds: number };
  /** Edition and FIPS 140-3 state; absent on servers older than the FIPS edition. */
  cryptography?: SystemCryptography;
  /**
   * Every registered flag with its current value (incl. spend_emphasis) —
   * the /admin/system panel renders one toggle per entry.
   */
  feature_flags: Record<string, boolean>;
  docs_feedback: Array<{ id: string; page: string; helpful: boolean; note: string; created_at: string }>;
  adapters: string[];
  /** True when the gateway runs in local-only mode (JANUS_LOCAL_ONLY): cost tracking disabled. */
  local_only?: boolean;
  /**
   * Performance mode (JANUS_PERFORMANCE_MODE, Business edition), decided at
   * startup. reason explains a request that was not honored.
   */
  performance_mode?: { requested: boolean; active: boolean; reason?: string };
  /**
   * Per-hop upstream timeouts in force right now, with provenance. Same
   * document as GET /api/v1/admin/system/upstream-timeouts; the System page
   * edits it through PATCH/DELETE on that endpoint.
   */
  upstream_timeouts: UpstreamTimeouts;
}

/** One set of upstream timeout values, in whole seconds. In `overrides`, 0 means "not overridden". */
export interface UpstreamTimeoutValues {
  connect_seconds: number;
  ttfb_seconds: number;
  total_seconds: number;
}

/**
 * Response of GET/PATCH/DELETE /api/v1/admin/system/discovery-interval — how
 * often the gateway polls every upstream for its model catalog (which doubles
 * as the reachability probe). Loaded from JANUS_DISCOVERY_INTERVAL_MINUTES at
 * boot; an administrator override is persisted and applied without a restart.
 */
export interface DiscoveryInterval {
  /** Cadence the scheduler honors right now. */
  effective_minutes: number;
  /** Environment value (JANUS_DISCOVERY_INTERVAL_MINUTES). */
  default_minutes: number;
  /** Stored override; 0 when none is set. */
  override_minutes: number;
  source: 'default' | 'override';
  min_minutes: number;
  max_minutes: number;
  updated_at?: string;
  last_run_at: string;
  next_run_at?: string;
}

/** Body of PATCH /api/v1/admin/system/discovery-interval; 0 reverts to the environment default. */
export interface DiscoveryIntervalPatch {
  minutes: number;
}

interface AccountingGap {
  model_name: string;
  upstream_id: string;
  upstream_name: string;
  modality: string;
  /** 'unmetered_modality' or 'measured_unpriced'. */
  accounting?: string;
  requests: number;
  last_seen_at: string;
}

export interface MeteringHealth {
  ok: boolean;
  window_days: number;
  summary: {
    upstream_reported: number;
    upstream_reported_cost: number;
    byte_estimated: number;
    unmetered: number;
    measured?: number;
    measured_unpriced?: number;
    gaps: AccountingGap[];
  };
}

/** Response of GET/PATCH/DELETE /api/v1/admin/system/upstream-timeouts. */
export interface UpstreamTimeouts {
  /** What the proxy enforces right now (defaults with overrides layered on). */
  effective: UpstreamTimeoutValues;
  /** Environment-derived values from JANUS_UPSTREAM_*_TIMEOUT_SECONDS. */
  defaults: UpstreamTimeoutValues;
  /** Administrator overrides persisted in the database; 0 per hop = inherit the default. */
  overrides: UpstreamTimeoutValues;
  /** Per hop, whether the effective value comes from the environment or an admin override. */
  source: { connect: 'env' | 'admin'; ttfb: 'env' | 'admin'; total: 'env' | 'admin' };
  /** When overrides were last saved; absent when nothing is overridden. */
  updated_at?: string;
  /** Largest value any hop may be set to (24h), for client-side validation. */
  max_seconds: number;
}

/** PATCH body: any subset; positive overrides, 0 reverts that hop to its env default. */
export type UpstreamTimeoutsPatch = Partial<UpstreamTimeoutValues>;

// --- Troubleshooting mode ---------------------------------------------------

/** One set of capture criteria. Lists are any-of; empty/absent = not applied. */
export interface TroubleshootingCriteria {
  models?: string[];
  user_ids?: string[];
  group_ids?: string[];
  upstream_ids?: string[];
  error_codes?: string[];
  http_statuses?: number[];
  outcome?: '' | 'success' | 'failure';
  tokens_in_gt?: number;
  tokens_in_lt?: number;
  tokens_out_gt?: number;
  tokens_out_lt?: number;
}

/**
 * Which proxied requests a troubleshooting session captures — three gates
 * evaluated together, rules-builder style:
 * - the top-level criteria are the *include* gate, combined by `match`
 *   (any = OR, all = AND); empty admits everything;
 * - `require` is the AND gate: every populated criterion must match;
 * - `exclude` is the NOT gate: matching any populated criterion vetoes.
 * Sessions saved before the optional gates existed simply omit them.
 */
interface TroubleshootingFilter extends TroubleshootingCriteria {
  /** How the top-level (include) criteria combine: all = AND, any = OR. */
  match: 'all' | 'any';
  require?: TroubleshootingCriteria;
  exclude?: TroubleshootingCriteria;
}

/** Bounds on captured data; 0 disables a bound, at least one must be set. */
interface TroubleshootingRetention {
  max_age_hours: number;
  max_count: number;
  max_bytes: number;
}

export interface TroubleshootingConfig {
  filter: TroubleshootingFilter;
  retention: TroubleshootingRetention;
  storage: 'database' | 'disk' | 'object';
  capture_request_body: boolean;
  capture_response_body: boolean;
  encrypt: boolean;
  max_body_bytes: number;
}

interface TroubleshootingSession {
  id: string;
  enabled: boolean;
  config: TroubleshootingConfig;
  created_by: string;
  created_at: string;
  updated_at: string;
  /** Zero time (0001-01-01…) when the session has no expiry. */
  expires_at: string;
  disabled_at: string;
}

interface TroubleshootingStats {
  count: number;
  total_bytes: number;
  oldest_at: string;
  newest_at: string;
}

/** S3 settings in GET /api/v1/admin/storage; the secret is never returned. */
export interface FileStorageS3 {
  endpoint: string;
  bucket: string;
  region: string;
  path_style: boolean;
  prefix: string;
  access_key_id: string;
  secret_set: boolean;
  ca_bundle: string;
}

/** Response of GET/PUT /api/v1/admin/storage. */
export interface FileStorageDocument {
  mode: 'database' | 's3';
  s3: FileStorageS3;
  env_managed: string[];
  max_object_bytes: number;
  usage: { database: { objects: number; bytes: number } };
  updated_at?: string;
  backends: string[];
}

/** Response of POST /api/v1/admin/storage/test. */
export interface FileStorageTestResult {
  ok: boolean;
  mode: string;
  latency_ms?: number;
  error?: string;
}

/** Response of GET/PUT/DELETE /api/v1/admin/troubleshooting. */
export interface TroubleshootingStatus {
  active: boolean;
  session: TroubleshootingSession | null;
  stats: TroubleshootingStats;
  backends: Array<'database' | 'disk' | 'object'>;
  encryption_available: boolean;
  max_body_bytes_ceiling: number;
  max_session_hours: number;
  retention_last_run_at: string;
  warnings: string[];
}

/** Body of PUT /api/v1/admin/troubleshooting. */
export interface TroubleshootingPut {
  enabled?: boolean;
  config: TroubleshootingConfig;
  /** Hours from now; 0/omitted = default (24), negative = no expiry. */
  expires_in_hours?: number;
}

/* --- Security gateway (admin) ------------------------------------------- */

export type SecgwCheckKind =
  'shape' | 'secrets' | 'pii' | 'terms' | 'prompt_injection' | 'content_safety' | 'image_safety' | 'video_safety';

/** One image safety category (GET /admin/image-safety). */
export interface ImageSafetyCategory {
  slug: string;
  name: string;
  description: string;
  always_blocks?: boolean;
  adult_default?: boolean;
}

/** GET/PUT /api/v1/admin/image-safety. */
export interface ImageSafetyDoc {
  settings: {
    classifier_model_id: string;
    timeout_ms?: number;
    max_dimension?: number;
    max_images?: number;
    video_classifier_model_id?: string;
    video_timeout_ms?: number;
    max_video_bytes?: number;
    max_video_seconds?: number;
    child_video_require_check?: boolean;
  };
  classifiers: Array<{ id: string; name: string; upstream_name: string; model_name: string }>;
  categories: ImageSafetyCategory[];
  classifier: string;
  state: 'ready' | 'not_configured' | 'unavailable';
  child_defaults: string[];
  adult_defaults: string[];
  /** Video safety: models whose Video input capability is on. */
  video_classifiers?: Array<{ id: string; name: string; upstream_name: string; model_name: string }>;
  video_classifier?: string;
  video_state?: 'ready' | 'not_configured' | 'unavailable';
  child_video_require_check?: boolean;
  video_limits?: { timeout_ms: number; max_bytes: number; max_seconds: number };
}
export type ClassifierRole = 'text_classification' | 'generative_guard' | 'decision';

/** One MLCommons hazard category as Llama Guard emits it. Served by the API; never hardcoded here. */
export interface SecgwCategory {
  code: string;
  name: string;
  tier: 'critical' | 'standard' | 'contextual';
}
export type SecgwCategoryGroup = 'safety' | 'family' | 'custom';

/** One security category (Security → Categories). */
export interface SecurityCategory {
  id: string;
  slug: string;
  name: string;
  includes: string;
  excludes: string;
  linked_slug: string;
  linked_name?: string;
  min_confidence: number;
  examples: string[];
  group: SecgwCategoryGroup;
  builtin: boolean;
  enabled: boolean;
  sort_order: number;
  used_by: string[];
  tier?: string;
  created_at: string;
  updated_at: string;
}

export interface SecurityCategoriesDoc {
  categories: SecurityCategory[];
  insights_categories: Array<{ slug: string; name: string; parent_slug: string }>;
  classifiers: Array<{ id: string; name: string; upstream_name: string; status: string }>;
  default_slugs: string[];
  max_per_check: number;
}

export interface SecurityCategoryScore {
  slug: string;
  name: string;
  probability: number;
  min_confidence: number;
  counts: boolean;
}

export interface SecurityCategoryTest {
  status: 'ok' | 'error';
  error?: string;
  classifier: string;
  ask: string;
  latency_ms: number;
  calls: number;
  scores: SecurityCategoryScore[];
  counted: string[];
}

export interface SecurityCategoryBatch {
  classifier: string;
  total: number;
  correct: number;
  failed: number;
  accuracy: number;
  elapsed_ms: number;
  calls_per_example: number;
  categories: Array<{
    slug: string;
    name: string;
    group: SecgwCategoryGroup;
    total: number;
    correct: number;
    accuracy: number;
    misses: Array<{
      expected: string;
      got: string;
      got_name: string;
      confidence: number;
      expected_probability: number;
      text: string;
      error?: string;
    }>;
  }>;
}
export type SecgwMode = 'observe' | 'redact' | 'block';
export type SecgwDirection = 'ingress' | 'egress' | 'both';

export interface SecgwCheck {
  kind: SecgwCheckKind;
  enabled: boolean;
  mode: SecgwMode;
  fail?: 'closed' | 'open';
  direction: SecgwDirection;
  options?: Record<string, unknown>;
  classifier_model_id?: string;
  hold_bytes?: number;
}

export interface SecgwPolicy {
  id: string;
  name: string;
  description: string;
  enabled: boolean;
  mandatory: boolean;
  checks: SecgwCheck[];
  capture: { prompt_injection_bodies?: boolean };
  synthetic_refusal: boolean;
  refusal_text?: string;
  /** Refuse live voice calls this policy applies to. */
  refuse_voice?: boolean;
  created_by_user_id: string;
  created_at: string;
  updated_at: string;
  binding_count: number;
}

export type SecgwScopeType = 'org' | 'group' | 'upstream' | 'service_token' | 'model' | 'managed_model' | 'personal_subscription';

export interface SecgwBinding {
  id: string;
  policy_id: string;
  scope_type: SecgwScopeType;
  scope_id: string;
  created_at: string;
  policy_name?: string;
  scope_name?: string;
}

export type SecgwMatchMode = 'exact' | 'substring' | 'regex' | 'fuzzy';
export type SecgwSeverity = 'low' | 'medium' | 'high' | 'critical';

export interface SecgwTermList {
  id: string;
  name: string;
  match_mode: SecgwMatchMode;
  severity: SecgwSeverity;
  /** Only present on the single-item read (audited). */
  terms?: string[];
  allow?: string[];
  term_count: number;
  created_at: string;
  updated_at: string;
}

type SecgwViolationAction = 'observed' | 'redacted' | 'blocked' | 'stream_cut' | 'supported' | 'withheld';

export interface SecgwViolation {
  id: string;
  request_id: string;
  usage_event_id: string;
  user_id?: string;
  service_token_id?: string;
  model_name: string;
  policy_id: string;
  binding_id: string;
  kind: string;
  rule_id: string;
  severity: string;
  direction: string;
  action: SecgwViolationAction;
  match_offset: number;
  match_length: number;
  /** A hash of the match — never the matched content itself. */
  match_hash: string;
  /** Only present on the single-item read (audited), and only for kinds that capture text. */
  match_text?: string;
  has_match_text: boolean;
  classifier_score?: number;
  classifier_model?: string;
  created_at: string;
  /**
   * Which path found it: absent for the /v1 gateway, 'inspect_proxy' for the
   * inspecting proxy (request_id is then an inspecting-proxy call, not a
   * request-log entry), 'tool_hook' for a tool's built-in check (request_id
   * is then a built-in check).
   */
  source?: string;
  /** Display names resolved at read time; absent when the referent was deleted. */
  user_label?: string;
  service_token_name?: string;
  policy_name?: string;
  term_list_name?: string;
  capture_disabled?: boolean;
  /** Category names of a content-safety finding, in rule_id order. */
  rule_names?: string[];
}

export type SecgwResolvedCheck = SecgwCheck & {
  policy_id: string;
  policy_name: string;
  binding_id: string;
  scope_type: SecgwScopeType;
  floor: boolean;
  /** The policies' own checks when several are combined, the strictest mode first. */
  parts?: SecgwResolvedCheck[];
};

interface SecgwTraceEntry {
  binding_id: string;
  policy_id: string;
  policy_name: string;
  scope_type: SecgwScopeType;
  scope_id?: string;
  outcome: 'applied' | 'skipped_disabled' | 'skipped_missing_policy' | 'overridden_by_mandatory';
  detail?: string;
  /** Enabled checks this binding contributed; switched-off sections never appear. */
  kinds?: string[];
}

export interface SecgwOverview {
  enabled: boolean;
  policies: number;
  policies_enabled: number;
  bindings: number;
  classifiers: number;
  violations_24h: Record<string, Record<string, number>>;
  protocols: string[];
  check_kinds: string[];
  top_categories_7d?: Array<{ slug: string; name: string; count: number }>;
}

/* --- Family safety (built-in, every edition) ------------------------------- */

export type FamilyState = 'protecting' | 'not_protecting' | 'off';
export type FamilyReason = 'no_model' | 'model_unavailable' | 'model_down' | 'no_one_assigned';

export interface FamilyAssignment {
  scope_type: 'user' | 'team';
  scope_id: string;
  /** The age range (Child Safety profile) it gets. */
  profile_id: string;
  name?: string;
  created_at?: string;
}

export type ChildOutcome = 'off' | 'answer' | 'block';

export interface ChildCategorySetting {
  outcome: ChildOutcome;
  /** '' = the built-in text. */
  instructions?: string;
}

/** One age range's rules (Child Safety profile). */
export interface ChildProfile {
  id: string;
  name: string;
  builtin: boolean;
  /** '' = the built-in text. */
  base?: string;
  categories: Record<string, ChildCategorySetting>;
  blocked_models: string[];
  /** Media tools the range may use in Chat (all off unless switched on). */
  media?: ChildMedia;
  sort_order?: number;
}

/** An age range's media switches (Child Safety). */
export interface ChildMedia {
  image: boolean;
  video: boolean;
  music: boolean;
  transcription: boolean;
  /** Live voice calls, checked while they are spoken. */
  voice: boolean;
  /** The model's own provider may search the web and X and open pages in Chat
   * (off: Janus searches the web and opens pages, and there is no X search). */
  provider_search: boolean;
}

export interface ChildBuiltinText {
  base: string;
  categories: Record<string, string>;
  outcomes: Record<string, ChildOutcome>;
}

export interface FamilyConfig {
  enabled: boolean;
  classifier_model_id: string;
  profiles: ChildProfile[];
  ask: 'together' | 'separately';
  timeout_ms: number;
  assignments: FamilyAssignment[];
  updated_at: string;
}

export interface FamilyCategory {
  slug: string;
  name: string;
  includes: string;
  excludes?: string;
}

export interface FamilyClassifier {
  id: string;
  name: string;
  classifier_role: ClassifierRole;
  upstream_id: string;
  upstream_name: string;
  hosted: boolean;
  recommended?: 'hosted_fastest' | 'local_fast' | 'local' | 'legacy' | 'hosted';
}

export interface FamilyDoc {
  family: FamilyConfig;
  categories: FamilyCategory[];
  safety_categories: FamilyCategory[];
  classifiers: FamilyClassifier[];
  /** Built-in text and default outcomes per age range (custom ranges: Kids). */
  builtin: Record<string, ChildBuiltinText>;
  tutor_rule: string;
  status: { state: FamilyState; reasons: FamilyReason[]; covered_users: number };
  recent: SecgwViolation[];
  support_message: string;
  withheld_note: string;
  /** Web search in Chat: on for everyone, the providers' own search allowed
   * for everyone, Janus's own search set up. */
  /** `others`: X search or reading web pages is on for everyone. */
  web_search?: { on: boolean; provider: boolean; janus: boolean; others?: boolean };
  /** Image safety status (always on for children). */
  image_safety?: { state: 'ready' | 'not_configured' | 'unavailable'; classifier: string; classifier_model_id: string };
  /** Video safety status (children's videos need it). */
  video_safety?: {
    state: 'ready' | 'not_configured' | 'unavailable';
    classifier: string;
    classifier_model_id: string;
    child_require_check: boolean;
  };
}

export interface SecgwEffective {
  subject: Record<string, unknown>;
  checks: SecgwResolvedCheck[];
  trace: SecgwTraceEntry[];
  family_covered?: boolean;
}

interface SecgwDryRunViolation {
  kind: string;
  rule_id: string;
  severity: string;
  action: string;
  message_index: number;
  offset: number;
  length: number;
  classifier_score?: number;
  rule_names?: string[];
}

export interface SecgwDryRunResult {
  action: '' | 'observed' | 'redacted' | 'blocked';
  violations: SecgwDryRunViolation[] | null;
  redactions: number;
  block_kind: string;
  classifier_failed: boolean;
  redacted_body?: unknown;
}

export interface SecgwRulesCatalog {
  secret_rules: Array<{ id: string; description: string; severity: string; enabled: boolean }>;
  pii_classes: string[];
}

/** One classifier call the security gateway made while inspecting a request. */
export interface SecgwClassifierRun {
  kind?: string;
  model_name: string;
  direction?: string;
  latency_ms: number;
  http_status: number;
  cost_nanousd?: number;
  findings: SecgwViolation[];
}

/** Who pays for classifier runs: nobody, or the request that caused them. */
export type ClassifierCostMode = 'separate' | 'request';

/** GET and PUT /api/v1/admin/system/classifier-cost */
export interface ClassifierCostSetting {
  mode: ClassifierCostMode;
}

/** GET /admin/requests/{id}/security */
export interface RequestSecurity {
  request_id: string;
  classifier_runs: SecgwClassifierRun[];
  /** Every classifier run the request caused; on_request is the part counted on the caller. */
  classifier_cost?: { runs: number; cost_nanousd: number; on_request_nanousd: number };
  other_violations: SecgwViolation[];
  /** Completeness of the newest request-violation sample, BEFORE excluding classifier findings. */
  violations_has_more: boolean;
  violations_limit: number;
  violations_scanned: number;
  violations_scope_available: boolean;
  action?: string;
}

/** A user's connected provider plan (personal subscription). */
export interface SubscriptionConnection {
  id: string;
  user_id: string;
  user_email?: string;
  provider: string;
  account_email: string;
  account_name: string;
  models: string[];
  /** The subset of models the owner chose to use; only these are callable. */
  selected_models: string[];
  status: 'active' | 'reauth_required';
  last_error: string;
  last_used_at: string;
  created_at: string;
  updated_at: string;
  /** When the current sign-in stops working; absent = no timed expiry. */
  access_expires_at?: string;
  /** Janus holds a refresh token and renews the sign-in itself. */
  auto_renews: boolean;
  /** Last background verification, and its transient failure if any. */
  checked_at?: string;
  check_error?: string;
  /** The vendor's own plan-usage snapshot, when it publishes one. */
  plan_usage?: SubscriptionPlanUsage;
  usage_at?: string;
  /** Janus's own count of traffic through this connection. Owner view only. */
  activity?: Partial<Record<'day' | 'week', SubscriptionActivity>>;
  /** Accepted reasoning_effort values per model ([] = takes none); absent = unknown. */
  reasoning_efforts?: Record<string, string[]>;
}

export interface SubscriptionActivity {
  requests: number;
  tokens_in: number;
  tokens_out: number;
}

export interface SubscriptionPlanUsage {
  plan?: string;
  windows: SubscriptionUsageWindow[];
  notes?: string[];
}

export interface SubscriptionUsageWindow {
  label: string;
  used_percent: number;
  used?: number;
  limit?: number;
  unlimited?: boolean;
  resets_at?: string;
}

export interface SubscriptionProvider {
  id: string;
  name: string;
  description: string;
  enabled: boolean;
  /** "device": sign in at the vendor with a code; "key": paste a vendor key. */
  auth: 'device' | 'key';
  key_help?: string;
  key_url?: string;
  connection: SubscriptionConnection | null;
}

/** Admin view of one provider: switch state and the vendor-terms note. */
export interface AdminSubscriptionProvider {
  id: string;
  name: string;
  description: string;
  admin_note: string;
  enabled: boolean;
  connections: number;
}

export interface AdminSubscriptions {
  offline: boolean;
  enabled: boolean;
  /** More than one person may connect the same vendor account. */
  sharing: boolean;
  providers: AdminSubscriptionProvider[];
  /** shared_account: someone else has the same vendor account connected. */
  connections: (SubscriptionConnection & { shared_account: boolean })[];
}

export interface SubscriptionDeviceStart {
  pending_id: string;
  provider: string;
  user_code: string;
  verification_uri: string;
  verification_uri_complete: string;
  interval_seconds: number;
  expires_at: string;
}

export interface SubscriptionPollResult {
  status: 'pending' | 'connected' | 'expired' | 'denied' | 'failed';
  message?: string;
  interval_seconds?: number;
  connection?: SubscriptionConnection;
}

/* --- Prompt classification (Administration → Usage insights) ------------- */

export interface ClassificationCategory {
  id: string;
  slug: string;
  name: string;
  description: string;
  parent_slug: string;
  builtin: boolean;
  enabled: boolean;
  sort_order: number;
  created_at: string;
  updated_at: string;
}

export interface ClassificationSettings {
  enabled: boolean;
  mode: 'async' | 'inline';
  protocol: 'systemone' | 'chat';
  upstream_id: string;
  model: string;
  sample_rate: number;
  timeout_ms: number;
  text_scope: 'context' | 'last_user' | 'all_user' | 'conversation';
  include_system_prompt: boolean;
  max_chars: number;
  include_service_tokens: boolean;
  concurrency: number;
  queue_size: number;
  subcategories: boolean;
  retention_days: number;
  updated_at: string;
}

export interface ClassifierUpstream {
  id: string;
  name: string;
  adapter_type: string;
  base_url: string;
  enabled: boolean;
  models: string[];
  decision_models: string[];
  systemone_url: string;
}

export interface ClassificationDocument {
  settings: ClassificationSettings;
  upstreams: ClassifierUpstream[];
  running: boolean;
  problem?: string;
  queue_depth: number;
  limits: { top_level: number; subcategories: number };
}

export interface ClassificationCount {
  key: string;
  label?: string;
  count: number;
  avg_confidence: number;
}

export interface ClassificationReport {
  from: string;
  to: string;
  bucket: 'day' | 'hour';
  classified: number;
  categories: Array<{
    category: string;
    count: number;
    share: number;
    avg_confidence: number;
    low_confidence: number;
    subcategories: ClassificationCount[];
    top_models: ClassificationCount[];
    top_people: ClassificationCount[];
  }>;
  series: Array<{ bucket: string; counts: Record<string, number> }>;
  by_team: Array<{ team_id: string; team: string; total: number; counts: Record<string, number> }>;
  health: {
    attempts: number;
    ok: number;
    errors: number;
    timeouts: number;
    dropped: number;
    avg_ms: number;
    p50_ms: number;
    p95_ms: number;
    max_ms: number;
    avg_queue_ms: number;
    /** Requests classifiers received (absent on older servers). */
    calls?: number;
    tokens_in: number;
    tokens_out: number;
    cost_nanousd: number;
    by_classifier: Array<{ classifier: string; mode: string; count: number; avg_ms: number; p50_ms: number; p95_ms: number }>;
  };
}

export interface ClassificationResult {
  id: string;
  created_at: string;
  request_id: string;
  user_id: string;
  user_name?: string;
  service_token_id?: string;
  team_ids: string;
  model_name: string;
  category: string;
  subcategory: string;
  confidence: number;
  probabilities?: Record<string, number>;
  status: 'ok' | 'error' | 'timeout' | 'dropped';
  error?: string;
  mode: string;
  protocol: string;
  classifier: string;
  latency_ms: number;
  queue_ms: number;
  input_chars: number;
  tokens_in: number;
  tokens_out: number;
  cost_nanousd: number;
  calls?: number;
}

export interface ClassificationTag {
  category: string;
  subcategory?: string;
  confidence: number;
  mode: 'inline' | 'async' | string;
  status: string;
  classifier: string;
  latency_ms: number;
  queue_ms: number;
  calls: number;
}

/** One classifier call captured by troubleshooting mode. */
export interface ClassifierRunTrace {
  feature: string;
  classifier: string;
  protocol: string;
  url?: string;
  mode: string;
  started_at: string;
  latency_ms: number;
  status: 'ok' | 'error' | 'timeout' | string;
  error?: string;
  questions?: string[];
  request?: unknown;
  response?: unknown;
}

export interface ClassifierProfileView {
  upstream_id: string;
  upstream_name: string;
  model: string;
  model_id?: string;
  role: string;
  call_style: '' | 'combined' | 'separate';
  max_options: number;
  wire_model: string;
  dialect: '' | 'systemone' | 'openai';
  effective_dialect: 'systemone' | 'openai';
  effective_style: 'combined' | 'separate';
  effective_max_options: number;
  used_by: string[];
}

/** A decision model's wire format, pricing and caller access (GET /admin/decision-models). */
export interface DecisionModelView {
  id: string;
  name: string;
  upstream_id: string;
  upstream_name: string;
  status: string;
  dialect: 'systemone' | 'openai';
  dialect_source: 'detected' | 'admin';
  wire_model: string;
  endpoint: string;
  cost_source: '' | 'provider' | 'card' | 'none';
  request_fee_usd: number;
  usd_per_mtok_in: number;
  usd_per_mtok_out: number;
  usd_per_mtok_cached: number;
  provider_reports_cost: boolean;
  grant_count: number;
  guarding: string[];
  grant_when_guarding: boolean;
  grantable: boolean;
  not_grantable_reason?: string;
}

export interface BenchmarkConfig {
  injection_model_id: string;
  safety_model_id: string;
  usage_insights: boolean;
  insights_mode: '' | 'inline' | 'async';
  style: '' | 'combined' | 'separate';
  levels: number[];
  requests_per_level: number;
  budget_ms: number;
}

export interface BenchmarkLevel {
  concurrency: number;
  requests: number;
  errors: number;
  p50_ms: number;
  p95_ms: number;
  max_ms: number;
  per_second: number;
  background_p50_ms?: number;
  background_p95_ms?: number;
  calls_per_request: number;
  within_budget: boolean;
}

export interface BenchmarkResult {
  plan?: string[];
  levels?: BenchmarkLevel[];
  max_concurrent?: number;
  single_ms?: number;
  stopped?: string;
}

export interface ClassifierBenchmark {
  id: string;
  created_at: string;
  finished_at?: string;
  created_by: string;
  status: 'running' | 'done' | 'failed';
  error?: string;
  config: Partial<BenchmarkConfig>;
  result: BenchmarkResult;
}

export interface ClassificationTestResult {
  status: string;
  error: string;
  category: string;
  subcategory: string;
  confidence: number;
  probabilities?: Record<string, number>;
  latency_ms: number;
  classifier: string;
  model: string;
  protocol: string;
  input_chars: number;
  tokens_in: number;
  tokens_out: number;
  cost_nanousd: number;
}

/** One row of the pricing accuracy report (a model, a provider, or all). */
export interface PriceAccuracyGroup {
  upstream_id?: string;
  upstream_name?: string;
  model_id?: string;
  model?: string;
  quoted_calls: number;
  compared_calls: number;
  quoted_nanousd: number;
  estimate_nanousd: number;
  /** Janus's price minus the quote. */
  diff_nanousd: number;
  /** diff over the quote, in percent; null when the quotes add up to $0. */
  diff_percent: number | null;
  within_1_percent: number;
  within_5_percent: number;
  /** Compared calls Janus priced at $0 while the provider charged. */
  no_price_calls: number;
  has_price_now?: boolean;
}

export interface PriceAccuracyCall {
  id: string;
  request_id: string;
  created_at: string;
  upstream_id: string;
  upstream_name: string;
  model_id: string;
  model: string;
  modality: string;
  internal: boolean;
  quoted_nanousd: number;
  estimate_nanousd: number;
  diff_nanousd: number;
  diff_percent: number | null;
}

export interface PriceAccuracyReport {
  start: string;
  end: string;
  totals: PriceAccuracyGroup;
  models: PriceAccuracyGroup[];
  providers: PriceAccuracyGroup[];
  worst: PriceAccuracyCall[];
}

/* --- Inspecting proxy (AI subscription tools) ------------------------------ */

/** The certificate people install, as the status and connect pages see it. */
export interface InspectProxyCA {
  kind: 'root' | 'intermediate';
  subject: string;
  issuer: string;
  not_after: string;
  sha256: string;
  days_left: number;
  download_url: string;
  /** Admin view only. */
  root_configured?: boolean;
  root_signs_intermediate?: boolean;
  intermediate?: { subject: string; issuer: string; not_after: string; sha256: string };
  warnings?: string[];
}

export interface InspectProxyStatus {
  enabled: boolean;
  listen_addr?: string;
  public_addr?: string;
  /** JANUS_PUBLIC_URL: its host goes in NO_PROXY so tool checks reach Janus directly. */
  public_url?: string;
  decrypted_hosts?: string[];
  unknown_hosts?: 'tunnel' | 'deny';
  fail_mode?: 'closed' | 'open';
  expiry_warning_days?: number;
  ca_download_path?: string;
  ca?: InspectProxyCA;
  ca_error?: string;
}

/** Counts and token totals; token sums cover only the usage_reported calls. */
export interface InspectProxyTally {
  requests: number;
  blocked: number;
  errors: number;
  usage_reported: number;
  tokens_in: number;
  tokens_out: number;
  tokens_cached: number;
  tokens_cache_write: number;
  last_seen: string;
}

export interface InspectProxyGroup extends InspectProxyTally {
  key: string;
  name?: string;
  email?: string;
  service_token?: string;
}

export interface InspectProxySummary {
  since: string;
  totals: InspectProxyTally;
  people: number;
  by_person: InspectProxyGroup[];
  by_provider: InspectProxyGroup[];
  by_client_app: InspectProxyGroup[];
  blocked_by_reason: { reason: string; count: number }[];
}

export interface InspectProxyEvent {
  id: string;
  created_at: string;
  user_id: string;
  service_token_id?: string;
  host: string;
  path: string;
  provider: string;
  client_app: string;
  requested_model: string;
  http_status: number;
  tokens_in: number;
  tokens_out: number;
  tokens_cached: number;
  tokens_cache_write_5m: number;
  tokens_cache_write_1h: number;
  usage_reported: boolean;
  decision?: string;
  policy_reason?: string;
  user_name: string;
  user_email: string;
  service_token_name?: string;
}

export interface InspectProxyEventsPage {
  events: InspectProxyEvent[];
  total: number;
  limit: number;
  offset: number;
}

/** GET /api/v1/me/inspect-proxy. */
export interface MyInspectProxy {
  enabled: boolean;
  public_addr?: string;
  /** JANUS_PUBLIC_URL: its host goes in NO_PROXY so tool checks reach Janus directly. */
  public_url?: string;
  proxy_user?: string;
  access?: 'allowed' | 'subscription_tools_blocked' | 'child_safety';
  recent?: InspectProxyEvent[];
  ca?: InspectProxyCA;
}

/* --- Built-in tool checks (prompt and tool hooks) --------------------------- */

/** One built-in check a coding tool asked Janus for. No prompt or tool content. */
export interface ToolHookEvent {
  id: string;
  created_at: string;
  user_id: string;
  service_token_id?: string;
  /** claude-code | codex */
  tool: string;
  /** UserPromptSubmit | PreToolUse | PostToolUse */
  event: string;
  session_id: string;
  cwd: string;
  /** The tool call checked (Bash, Write, an MCP tool); empty for a prompt. */
  tool_name: string;
  decision: 'allow' | 'block' | 'error' | string;
  policy_reason?: string;
  latency_ms: number;
  client_user_agent: string;
  user_name: string;
  user_email: string;
  service_token_name?: string;
}

export interface ToolHookEventsPage {
  events: ToolHookEvent[];
  total: number;
  limit: number;
  offset: number;
}

export interface ToolHookToolTally {
  tool: string;
  calls: number;
  blocked: number;
  errors: number;
  people: number;
  last_seen: string;
}

/** GET /api/v1/admin/tool-hooks/status. */
export interface ToolHooksStatus {
  endpoints: Record<string, string>;
  public_url: string;
  fail_mode: 'closed' | 'open';
  since: string;
  tools: ToolHookToolTally[];
}

/** GET /api/v1/me/tool-checks. */
export interface MyToolChecks {
  in_use: boolean;
  public_url: string;
  endpoints: Record<string, string>;
  recent: ToolHookEvent[];
}
