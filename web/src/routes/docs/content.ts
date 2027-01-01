/**
 * Documentation content.
 *
 * The error catalog and glossary are the authoritative in-product reference —
 * every error surface in the app deep-links into `#<code>` anchors here, so
 * these entries must stay in step with internal/httpapi/errors.go.
 *
 * The changelog page is not authored here: its sections come from
 * changelog.generated.ts, which `web/scripts/gen-docs.mjs` derives from the
 * repository-root CHANGELOG.md at build time (drift-checked in CI).
 */
import { CHANGELOG } from './changelog.generated';

/**
 * How a pricing table is laid out. Each provider modality bills differently,
 * and the table shape follows the billing model rather than forcing every
 * rate into one grid:
 * - `tokens`: the classic per-1M-token grid (chat, embeddings).
 * - `voice`: text-to-speech — providers quote per minute or per 1M
 *   characters; one column carries the provider's own unit and the last
 *   column the per-1M-token equivalent to type into a Janus rate card.
 * - `image`: per-1M-token rates with Image/Text sub-rows under each model,
 *   plus tabs (Standard / Batch) when the provider prices tiers separately.
 * - `transcription`: per-minute rates with a use-case column and separate
 *   audio-input and text-output columns.
 * - `realtime`: per-1M-token rates with Audio/Text/Image sub-rows under
 *   each model.
 */
type PricingVariant = 'tokens' | 'voice' | 'image' | 'transcription' | 'realtime';

/** One line of a pricing table. `group` names the model a sub-row belongs to; `tag` is its modality pill. */
export interface PricingRow {
  cells: string[];
  /** Model this row belongs to; consecutive rows sharing a group render as one block. */
  group?: string;
  /** Modality/kind pill shown in the first cell of a sub-row (Image, Text, Audio, per minute…). */
  tag?: string;
  /** Emphasize the cell at this index (the figure an admin should copy into Janus). */
  highlight?: number;
}

interface PricingTab {
  label: string;
  rows: PricingRow[];
}

export interface PricingTable {
  variant: PricingVariant;
  caption: string;
  /** The unit every numeric cell is quoted in, shown under the caption. */
  unit: string;
  columns: string[];
  /** Either a single body of rows or several tabs (e.g. Standard / Batch). */
  rows?: PricingRow[];
  tabs?: PricingTab[];
  footnote?: string;
}

interface DocSection {
  heading: string;
  body: string[];
  code?: { language: string; code: string };
  pricing?: PricingTable;
}

export interface DocPage {
  slug: string;
  title: string;
  summary: string;
  group: 'Get started' | 'User guide' | 'Admin guide' | 'Reference';
  sections: DocSection[];
}

export interface ErrorEntry {
  code: string;
  status: number;
  when: string;
  action: string;
  retryable: boolean;
  /** For a group of codes: each with what it means. */
  codes?: Array<{ code: string; meaning: string }>;
}

export const ERROR_CATALOG: ErrorEntry[] = [
  {
    code: 'policy.token_invalid',
    status: 401,
    when: 'The bearer token is absent, malformed, revoked, or belongs to a deleted account.',
    action: 'Create a new token on the API Tokens page and update the tool that failed.',
    retryable: false,
  },
  {
    code: 'policy.user_disabled',
    status: 403,
    when: 'The account behind the token has been deactivated by an administrator.',
    action: 'Contact a Janus administrator. Tokens stay valid but every call is refused while the account is disabled.',
    retryable: false,
  },
  {
    code: 'policy.model_not_granted',
    status: 403,
    when: 'The caller asked for a model that is not enabled, or that they hold no grant for.',
    action: 'Call GET /v1/models to see what you can use, and ask an administrator for a grant if the model is missing.',
    retryable: false,
  },
  {
    code: 'policy.endpoint_blocked',
    status: 403,
    when: 'A policy blocking rule matched the request. The reason field names the rule and the clause that fired.',
    action: 'Read the reason. If the block is wrong, an administrator can adjust the rule in Admin → Policy rules.',
    retryable: false,
  },
  {
    code: 'policy.security_blocked',
    status: 403,
    when: 'A Security Gateway policy refused the request or withheld the response. error.param names the check kind (secrets, pii, terms, shape, prompt_injection, content_safety, image_safety, video_safety); the rule and the matched text are never returned. On a stream this arrives as a final in-band error frame followed by [DONE]. If the message says the policy fails closed, the classifier behind a check was unreachable — nothing matched. Child Safety uses the same code when a model or endpoint is blocked for a child account.',
    action:
      'Remove the flagged material and retry. If you believe this is a mistake, an administrator can look the request up by request_id under Admin → Security → Violations.',
    retryable: false,
  },
  {
    code: 'policy.quota_exceeded',
    status: 429,
    when: 'A tokens, spend, request or media quota is used up for the current window, or a picture, video or sound request would go over one.',
    action: 'Wait until reset_at, or ask an administrator to raise the limit. Retrying earlier will fail the same way.',
    retryable: true,
  },
  {
    code: 'policy.voice_limit',
    status: 429,
    when: 'A limit on voice calls was reached: too many at once for you or for the gateway replica (429, before the call), a call is already open in the same chat (409), or the longest call or longest silence (an error event that ends the call).',
    action:
      'End another call or start a new one; for a second call in one chat, end the first or start a new chat. An administrator sets the limits under Administration → Settings → General → Voice calls.',
    retryable: true,
  },
  {
    code: 'policy.voice_event_refused',
    status: 403,
    when: 'During a voice call your program sent an event Janus does not pass on, such as a change of model, a stored prompt, or a tool that runs at the provider. It arrives as an error event; the call goes on.',
    action: 'Read error.message, which says what to send instead. See Live voice calls.',
    retryable: false,
  },
  {
    code: 'policy.rate_limit',
    status: 429,
    when: 'A per-endpoint rate limit was exceeded.',
    action: 'Back off for the number of seconds in retry_after and try again.',
    retryable: true,
  },
  {
    code: 'policy.response_too_large',
    status: 500,
    when: "A streamed response grew past the gateway's response size cap (JANUS_MAX_RESPONSE_BYTES). The text before this point was delivered and this arrives as a final in-band error frame (the HTTP status was already 200). A non-streamed response over the cap is delivered whole, unless a safety check has to read it or Janus has to convert it (some speech models): then it is refused, a conversion with HTTP 502.",
    action:
      'Ask for a shorter answer (lower max_tokens, or split the task). If large responses are expected, an administrator can raise JANUS_MAX_RESPONSE_BYTES.',
    retryable: false,
  },
  {
    code: 'policy.service_token_scope',
    status: 403,
    when: 'A service token was used outside the /v1 inference API, for example against a dashboard or admin endpoint. Service tokens only authenticate model calls.',
    action: 'Use the service token only for /v1 requests. For the web API, sign in with a user account.',
    retryable: false,
  },
  {
    code: 'policy.service_token_expired',
    status: 401,
    when: 'The service token has passed its expiry date. This is different from a revocation: nobody turned it off, it aged out.',
    action: 'Ask a Janus administrator to issue a replacement under Admin → Service tokens and update the integration.',
    retryable: false,
  },
  {
    code: 'policy.managed_model_unavailable',
    status: 503,
    when: 'The managed model (alias) you called points at a model that is missing or disabled. Your request is correct; the alias needs repairing.',
    action: 'Contact a Janus administrator. Until it is fixed, call another model from GET /v1/models directly.',
    retryable: true,
  },
  {
    code: 'policy.managed_model_fallback_exhausted',
    status: 503,
    when: "The managed model's target is unavailable and the fallback configured for exactly that case cannot take over either. The message names both reasons.",
    action:
      'Retry in a few minutes; if it persists, contact a Janus administrator with the request_id so they can fix the target or the fallback.',
    retryable: true,
  },
  {
    code: 'policy.subscription_reauth_required',
    status: 403,
    when: 'The call used one of your personal provider subscriptions (my/… models) and its stored sign-in no longer works: it expired, was revoked at the provider, or the password changed.',
    action: 'Open the Subscriptions page and connect that subscription again, then retry.',
    retryable: false,
  },
  {
    code: 'upstream.unavailable',
    status: 503,
    when: 'The provider behind the requested model could not be reached, its credentials could not be decrypted, or an administrator turned its upstream off (the message says so, and the model is no longer listed).',
    action:
      'Retry shortly. If it persists, or the upstream is turned off, an administrator should check that upstream under Administration → Upstreams.',
    retryable: true,
  },
  {
    code: 'upstream.stream_interrupted',
    status: 502,
    when: 'The provider ended a streaming response early: its connection dropped, or it closed the stream without a [DONE], finish_reason or usage block. A Responses stream that ends with response.failed is logged with this code too; there the provider’s own event tells the caller. The HTTP status was already 200, so this arrives as a final in-band error frame (502 is the status inside that frame) and the text before it is incomplete.',
    action:
      'Retry the request. If it keeps happening, an administrator should check the upstream server (restarts, out-of-memory kills, proxies with short idle timeouts). The request log shows these with this code.',
    retryable: true,
  },
  {
    code: 'request.stopped',
    status: 499,
    when: 'The request was stopped before it finished: someone pressed Stop on a Chat reply, or the app that sent it closed the connection. This is not an error. The request log shows it as Stopped, and it is left out of error counts and model health.',
    action:
      'Nothing to fix. Send the request again if you still want the answer. Tokens generated before the stop are billed; a request stopped before any output costs nothing.',
    retryable: true,
  },
  {
    code: 'upstream.rate_limit',
    status: 429,
    when: 'The provider throttled the gateway itself.',
    action: 'Back off and retry. Janus never retries generative calls for you, because a retry is a second charge.',
    retryable: true,
  },
  {
    code: 'invalid_request_error',
    status: 400,
    when: 'The request body was malformed, or a required field such as `model` was missing. The same code is used, with HTTP 413, when a body is too large (more than 64 KB for sign-in and account requests, or more than the provider adapter can rewrite), and with HTTP 409 when an admin change conflicts with things that depend on it.',
    action:
      'Read the message and param field, fix the request, and send it again. For 413, send a smaller payload; for 409, deal with the dependents the message names first.',
    retryable: false,
  },
  {
    code: 'not_found_error',
    status: 404,
    when: 'The path does not exist on this gateway, or the item it names (a token, model, request, team…) was not found or is not visible to you.',
    action: 'Check the URL and the id. For model calls the base URL must end in /v1; for model names call GET /v1/models.',
    retryable: false,
  },
  {
    code: 'authentication_error',
    status: 401,
    when: 'A browser request reached an API route without a valid session, or the session expired or idled out.',
    action: 'Sign in again. Sessions last 24 hours, or 4 hours of inactivity, whichever comes first.',
    retryable: false,
  },
  {
    code: 'permission_error',
    status: 403,
    when: 'The signed-in account lacks the role required for an administrative action.',
    action: 'Ask an administrator to perform the action or to grant you the role.',
    retryable: false,
  },
  {
    code: 'license.required',
    status: 402,
    when: 'An administrator tried to create something new (an upstream, token, model…) while the gateway has no license key installed, or its key has expired past the grace period or is invalid. Everything already configured keeps working.',
    action:
      'An administrator installs or renews the license key under Administration → Settings → License & updates. The Community key is free at janusedge.com/download#community-key.',
    retryable: false,
  },
  {
    code: 'license.feature_not_licensed',
    status: 402,
    when: 'An administrator tried to switch on a feature the installed edition does not include (for example load balancing or guardrail enforcement).',
    action:
      'Install a key for an edition that includes the feature under Administration → Settings → License & updates, or leave the feature off.',
    retryable: false,
  },
  {
    code: 'license.seats_exhausted',
    status: 402,
    when: 'An administrator tried to create a new local account, or turn a disabled account back on, while every licensed seat is in use. A seat is a user active in the last 30 days.',
    action:
      'Add seats to the license under Administration → Settings → License & updates, or wait for an inactive user to free a seat.',
    retryable: false,
  },
  {
    code: 'license.node_limit',
    status: 503,
    when: 'More gateway replicas are running than the license covers, and this replica (one that started after the licensed ones) has been outside the licensed node count for more than 15 minutes.',
    action:
      'Scale the gateway down to the licensed node count, or install a key with more nodes under Administration → Settings → License & updates. Other replicas keep serving.',
    retryable: true,
  },
  {
    code: 'audit.write_failed',
    status: 500,
    when: 'The gateway runs the STIG profile (JANUS_STIG_PROFILE=true), and an administrative change was refused because its audit record could not be written. The change was not saved.',
    action:
      'Check the database (disk space, permissions, connectivity) and the gateway log, then make the change again. Reads keep working.',
    retryable: true,
  },
  {
    code: 'server_error',
    status: 500,
    when: 'The gateway hit an unexpected internal failure.',
    action: 'Retry once. If it recurs, quote the request_id from the response to whoever operates the gateway.',
    retryable: true,
  },
  {
    code: 'tools_unsupported',
    status: 400,
    when: 'The request has tools and the custom engine model it names cannot call tools.',
    action: 'Send the request without tools, or choose a model that supports tool calling.',
    retryable: false,
  },
  {
    code: 'team_action_failed',
    status: 409,
    when: 'A team change was refused: for example the team is archived, or it would lose its last leader. The message says which.',
    action: 'Change what the message names, then try again.',
    retryable: false,
  },
  {
    code: 'sign-in-errors',
    status: 401,
    when: 'Signing in or out on the web app failed. The status is 401, 403, 423, 429 or 503, depending on the code:',
    action: 'Follow the message. An administrator can unlock an account and reset its password or authenticator under People.',
    retryable: false,
    codes: [
      { code: 'bad_credentials', meaning: 'The email address or the password is wrong.' },
      {
        code: 'bad_code',
        meaning:
          'The code of the authenticator app is wrong or was used already. Check the time on the phone and try the next code.',
      },
      {
        code: 'locked',
        meaning: 'Too many wrong passwords. Wait until the time in the message, or ask an administrator to unlock the account.',
      },
      { code: 'rate_limited', meaning: 'Too many attempts from this address or for this account. Wait a minute.' },
      { code: 'pending_expired', meaning: 'It took too long to enter the code. Start signing in again.' },
      { code: 'totp_unsupported', meaning: 'The authenticator uses HMAC-SHA-1, which this installation does not accept.' },
      { code: 'password_change_required', meaning: 'The password must be changed before anything else.' },
      { code: 'banner_required', meaning: 'The notice on the sign-in page was not acknowledged.' },
      { code: 'sign_in_refused', meaning: 'The account may not sign in. The message says why.' },
      { code: 'directory_unavailable', meaning: 'The LDAP directory cannot be reached. Janus accounts still work.' },
      { code: 'sign_out_failed', meaning: 'The session could not be ended. Try again.' },
    ],
  },
  {
    code: 'report-errors',
    status: 400,
    when: 'A call under /api/v1/reports was refused. The status is 400, 403, 404, 409, 410, 422, 429 or 502, depending on the code:',
    action: 'Change what the message names. Some errors carry more fields, for example suggested_fix, field or status.',
    retryable: false,
    codes: [
      {
        code: 'parameters_required',
        meaning: 'The report asks for values before it runs. Send them as parameters; the error lists them.',
      },
      {
        code: 'invalid_parameters',
        meaning: 'A value for one of the report’s questions is not allowed, or the report asks none.',
      },
      { code: 'too_large', meaning: 'The report would read more rows than allowed. suggested_fix says what to narrow.' },
      {
        code: 'too_many_active',
        meaning:
          'The person already has the most reports queued or running at once (limit). Wait for one to finish or cancel one.',
      },
      { code: 'run_active', meaning: 'The run is still going. Wait for it or cancel it.' },
      {
        code: 'not_retryable',
        meaning:
          'Only a failed, canceled or expired run can be tried again, and only when it would not fail for the same reason.',
      },
      { code: 'rerun_not_available', meaning: 'This is somebody else’s personal report.' },
      { code: 'report_access_denied', meaning: 'You can no longer use the saved report this run came from.' },
      { code: 'access_changed', meaning: 'The owner’s access changed. They need to review the report’s scope.' },
      { code: 'owner_inactive', meaning: 'The person who asked for the report can no longer run reports.' },
      { code: 'admin_required', meaning: 'Only administrators can do this.' },
      { code: 'not_complete', meaning: 'The report has not finished, or has expired.' },
      { code: 'not_ready', meaning: 'The export is still being made. Ask again in a moment.' },
      { code: 'export_failed', meaning: 'The export could not be made. Create a new one.' },
      { code: 'expired', meaning: 'The rows or the file are no longer stored. Run the report again.' },
      { code: 'not_found', meaning: 'There is no such export.' },
      { code: 'report_not_found', meaning: 'There is no such saved report.' },
      { code: 'report_changed', meaning: 'The report changed since you opened it. Reload it.' },
      { code: 'already_current', meaning: 'This version is already the current one.' },
      { code: 'unknown_section', meaning: 'The report has no section with this name.' },
      { code: 'invalid_limit', meaning: 'limit is not a positive whole number.' },
      { code: 'invalid_status', meaning: 'status is not one of the listed run states.' },
      { code: 'invalid_cursor', meaning: 'The page cursor is not valid. Start from the first page.' },
      { code: 'invalid_query', meaning: 'A query value of the result page is out of range.' },
      { code: 'invalid_sort', meaning: 'sort is not a column of the section.' },
      { code: 'invalid_format', meaning: 'The export format is not offered.' },
      { code: 'invalid_calculated', meaning: 'A calculated column is not valid. field_errors names it.' },
      { code: 'invalid_pivot', meaning: 'The pivot settings do not fit the report.' },
      { code: 'invalid_view', meaning: 'The saved view does not fit the report.' },
      { code: 'invalid_revision', meaning: 'The version is not a positive whole number.' },
      { code: 'invalid_retention', meaning: 'The retention setting is out of range.' },
      { code: 'invalid_drill', meaning: 'The drill-down is not valid for this result.' },
      { code: 'drill_not_ready', meaning: 'Drill-down works once the report has finished.' },
      { code: 'drill_not_available', meaning: 'This is somebody else’s personal report.' },
      { code: 'drill_too_deep', meaning: 'The result cannot be narrowed further.' },
      { code: 'drill_value_not_in_result', meaning: 'The value is not in this result.' },
      { code: 'invalid_template', meaning: 'The template is not valid. field names what to change.' },
      { code: 'name_taken', meaning: 'Another template has this name.' },
      { code: 'version_conflict', meaning: 'Somebody else updated the template. Reload it.' },
      { code: 'not_published', meaning: 'The template is no longer published.' },
      { code: 'template_unavailable', meaning: 'The template cannot be used with your access.' },
      { code: 'share_scope_denied', meaning: 'You cannot share this report with these people.' },
      { code: 'already_revoked', meaning: 'The share was already stopped.' },
      { code: 'not_failed', meaning: 'Only a failed delivery can be sent again.' },
      { code: 'email_not_set_up', meaning: 'Email is not set up on this server.' },
      { code: 'email_failed', meaning: 'The mail server refused the message. The error text has its answer.' },
      { code: 'invalid_share', meaning: 'The share settings are not valid.' },
      { code: 'invalid_delivery', meaning: 'The way a schedule sends its report is not valid.' },
      { code: 'invalid_delivery_settings', meaning: 'The delivery settings of this server are not valid.' },
      { code: 'invalid_type', meaning: 'type is not a kind of recipient.' },
      { code: 'invalid_webhook', meaning: 'The webhook address or its settings are not valid.' },
      { code: 'webhook_failed', meaning: 'The webhook’s server did not accept the test.' },
    ],
  },
];

export const GLOSSARY: Array<{ term: string; definition: string }> = [
  {
    term: 'Adapter',
    definition:
      'The plug-in that translates between the OpenAI wire format and one provider’s protocol. Janus ships adapters for OpenAI-compatible endpoints, Google Gemini, Anthropic, AWS Bedrock, Google Vertex, Ollama, vLLM, llama.cpp, and Hugging Face TEI.',
  },
  { term: 'Upstream', definition: 'A configured provider endpoint: a base URL, an adapter type, and an encrypted credential.' },
  {
    term: 'Model',
    definition:
      'One model discovered on an upstream. Discovered models stay disabled until an administrator approves and prices them.',
  },
  {
    term: 'Grant',
    definition:
      'Permission for a user, a group, all users, a team, all teams, or a service token to call a model. Personal access combines direct, group and all-users grants — the most permissive match wins. Working under a team uses only that team’s grants and all-teams grants.',
  },
  {
    term: 'Rate card',
    definition:
      'The prices used to attribute spend: five per-million-token rates (input, output, cached input, 5-minute and 1-hour cache writes) plus price lines for other units, such as per image or per second of video. Rate cards are versioned with an effective-from date so historical usage keeps its original price.',
  },
  {
    term: 'Modality',
    definition:
      'What kind of work a request performs: chat, embedding, image, audio, tts, stt, video, function, response, assistant, thread, file, moderation, or fine_tune.',
  },
  {
    term: 'Cached tokens',
    definition:
      'Input tokens the provider served from its own prompt cache, billed at the cached rate. They are part of the input tokens (tokens_in) for every provider.',
  },
  {
    term: 'Input tokens',
    definition:
      'Input tokens include cached tokens, as providers bill them: the whole prompt, fresh input plus cache reads plus cache writes, for every provider. Anthropic and Bedrock report the three parts separately; Janus adds them up, the same way OpenAI-style providers already count cached tokens inside prompt_tokens. Quotas on input tokens, the Input tokens tiles, the request log, exports, metrics and OpenAI-format responses (prompt_tokens) all count the whole prompt; each part is still billed at its own rate. Cache hit rate is cached tokens ÷ input tokens.',
  },
  {
    term: 'Cache-write tokens',
    definition:
      'Tokens written to the provider’s prompt cache (5-minute or 1-hour), part of the input tokens. They are billed at the model’s cache-write rates; providers that do not report them meter zero.',
  },
  {
    term: 'Context window',
    definition: 'The maximum number of tokens a model accepts as input (context_window). 0 is shown as a dash, meaning unknown.',
  },
  {
    term: 'Quota window',
    definition:
      'The period a limit is measured over. Calendar windows (day, week starting Monday, month) snap to UTC boundaries; rolling windows (24 hours, 7 days, 30 days) slide continuously.',
  },
  {
    term: 'Breach behavior',
    definition:
      'What happens when a limit is crossed mid-request. The default lets the in-flight request finish and refuses the next one; hard-kill cuts a stream within a fraction of a second of the limit being crossed and ends it with a policy.quota_exceeded error frame. Non-streaming requests always finish.',
  },
  {
    term: 'TTFB',
    definition: 'Time to first byte — how long the provider took to start responding, separate from total latency.',
  },
  {
    term: 'Policy rule',
    definition:
      'A composable block rule over client-supplied signals. A policy control, not a security control: every signal but the token can be spoofed.',
  },
];

export const PAGES: DocPage[] = [
  {
    slug: 'getting-started',
    title: 'Quick start',
    summary: 'From first sign-in to a metered request in about five minutes.',
    group: 'Get started',
    sections: [
      {
        heading: '1. Sign in',
        body: [
          'Open Janus. With SSO configured, choose “Continue with corporate SSO” (or “Continue with” your identity provider): your account is created automatically on first sign-in, and your group memberships are read from the identity token each time. Without SSO, sign in with the Janus account your administrator created for you (you will be asked to choose your own password the first time).',
          'On a brand-new gateway without SSO, the first visit asks you to create the administrator account; with SSO, administrators come from the configured admin emails or admin groups. Administrators take seats too; only the bootstrap administrator can always sign in. If every licensed seat is in use, a new user’s first sign-in is refused until an administrator adds seats.',
          'You do not need to be added to an allowlist to sign in. What you can *do* is controlled by model grants.',
        ],
      },
      {
        heading: '2. Create a token',
        body: [
          'Go to API Tokens and choose “Create token”. Name it after the tool that will use it — that is what makes revoking a single integration safe later. Pick its Token context — Personal or one of your teams — which decides the models and quotas the token uses.',
          'The value is displayed once. Janus stores only a SHA-256 digest and genuinely cannot show it again.',
        ],
      },
      {
        heading: '3. Point your tool at the gateway',
        body: [
          'Janus speaks the OpenAI API. Set the base URL to your gateway’s API root, ending in /v1 (Help shows the exact value), and use your token as the API key. Everything else in your client stays the same.',
        ],
        code: {
          language: 'bash',
          code: `export JANUS_BASE_URL="https://your-gateway"
export JANUS_API_KEY="janus_…"

curl "$JANUS_BASE_URL/v1/chat/completions" \\
  -H "Authorization: Bearer $JANUS_API_KEY" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model": "MODEL_NAME",
    "messages": [{"role": "user", "content": "Hello from Janus"}]
  }'`,
        },
      },
      {
        heading: '4. Watch it land',
        body: [
          'Open your dashboard. The request appears within a few seconds with its token counts, latency, and attributed cost.',
          'If the call was refused, the error carries a stable code — look it up in the error catalog.',
        ],
      },
      {
        heading: 'Gemini CLI and Google SDKs',
        body: [
          'Gemini CLI and Google\u2019s google-genai SDKs speak Google\u2019s own Gemini API, which Janus serves too (under /v1beta). Point the base URL at your gateway without /v1 and use your Janus token as the Gemini API key. Gemini CLI also needs its auth type set to an API key in ~/.gemini/settings.json; without it, it stops with \u201cInvalid auth method selected\u201d.',
          'Any model you are granted works, not only Gemini models: a Gemini model on a Google upstream is passed through unchanged, and any other model is translated to and from Gemini\u2019s format. Gemini CLI asks for its own default models (for example gemini-3.5-flash-lite to pick a model, then a Flash or Pro model), so either ask an administrator to grant those names, or choose a model with -m or model.name in settings.json. Requests are recorded with the app gemini-cli.',
        ],
        code: {
          language: 'bash',
          code: `export GOOGLE_GEMINI_BASE_URL="https://your-gateway"
export GEMINI_API_KEY="janus_…"

# ~/.gemini/settings.json
# {"security": {"auth": {"selectedType": "gemini-api-key"}}}

gemini -m gemini-2.5-flash -p "Hello from Janus"`,
        },
      },
    ],
  },
  {
    slug: 'guides/tokens',
    title: 'Working with tokens',
    summary: 'Create, rotate, and revoke credentials safely.',
    group: 'User guide',
    sections: [
      {
        heading: 'One token per tool',
        body: [
          'A token identifies you, not a device. Issuing one per tool means you can revoke a single integration — a laptop that was lost, a CI runner that was retired — without breaking everything else you use.',
        ],
      },
      {
        heading: 'Rotating safely',
        body: [
          'Create the replacement first, update the tool, confirm traffic is flowing on the new token in the request log, and only then revoke the old one. Revocation takes effect at once on every gateway replica.',
          'Re-issue on the API Tokens page does this in one step: it creates a new token with the same name and context and shows its value once. For a token that is still active you choose whether to revoke the old one at the same time (tools still using it are refused at once) or keep it working while you move each tool over.',
          'Tokens revoked more than 7 days ago are hidden from the list; the line under the table says how many and shows them again.',
        ],
      },
      {
        heading: 'Token context',
        body: [
          'Each token works either as Personal or as one of your teams, chosen when you create it. The context decides which models and quotas the token uses, whatever team you have selected in the browser.',
          'Use Change team on the API Tokens page to move a token to another context without replacing the key; you can choose to move its existing usage too, which also moves it between quotas. If you leave the team a token is bound to, the token stops working until you change its context.',
        ],
      },
      {
        heading: 'What is stored',
        body: [
          'Janus stores a SHA-256 digest of the token plus its first characters for display. The value itself is never written to the database, the logs, or any metric.',
        ],
      },
    ],
  },
  {
    slug: 'guides/models',
    title: 'Choosing a model',
    summary: 'How the model list is filtered and priced.',
    group: 'User guide',
    sections: [
      {
        heading: 'You see what you are granted',
        body: [
          'GET /v1/models returns the enabled models and managed models granted to you — directly, through one of your groups, or through an all-users grant — plus the models of your own connected subscriptions (my/…), which need no grant. Without grants you can only use your own subscriptions.',
          'When you work under a team — through a team token or the Working under selector — only that team’s grants and all-teams grants count, so you see only that team’s models.',
          'If a model you expect is missing, ask an administrator to grant it. Nothing about your account needs to change.',
        ],
      },
      {
        heading: 'Model names can be curated',
        body: [
          'Administrators can edit a model’s display name, context window and prices in Admin → Models → Edit. The catalog then lists the model under that name, and it becomes the name to use in the model field of your requests; the raw upstream identifier is reported alongside it as janus.native_name. Use the model name shown in the catalog — not the provider\u2019s own catalog — when configuring a tool.',
          'Renames are backward compatible: the original upstream name keeps resolving forever, so a tool configured before a rename never breaks. One limitation: a request that carries the display name in a body the gateway cannot rewrite (file uploads and other non-JSON payloads) is refused with an error naming the native model name to use instead.',
          'Each model also has Capabilities, at the bottom of its Edit drawer: what it takes in (text, images, audio, video, files), what it gives back, whether it thinks before answering and at which levels, which parameter limits its output, which parameters it refuses, and whether it takes function tools and JSON schema output. Janus fills these in from what the provider publishes in its model list each time models are discovered (Anthropic, xAI, OpenRouter, Mistral, DeepSeek, Moonshot, Cerebras, Groq, Gemini, Bedrock, Ollama, llama.cpp and TEI say some or all of it; OpenAI and vLLM say almost nothing). Every value shows where it came from: From the provider, Measured by Janus, or Set by an administrator. “Not known” means no source has said, which is different from No. Set a value only where the automatic one is wrong; yours wins and is kept across discovery, and choosing Automatic removes it. Changes are in the audit log as model_capabilities_updated.',
          'What the provider does not say, Janus measures. When you enable a chat model (and when you press Measure now in its Capabilities section, or on its card under Models), Janus sends that model up to 30 small requests through its upstream and records what it learns: which parameter limits output, whether it reasons when nothing is said, the reasoning effort values it accepts, the setting that turns reasoning off (judged by a reply that came back without reasoning, not by the request being accepted), whether it sees a test image, hears a test sound (it must say the number spoken in a short clip) and watches a test video (it must name the color that fills a one-second clip), sent the way Chat sends attached files, whether it calls a test function, fits a JSON schema, and which sampling settings it refuses (temperature, top_p, top_k, frequency_penalty, presence_penalty). A value is recorded only on evidence: a reply that shows the behavior, or a refusal that names the setting. Servers that accept and ignore settings they do not know (vLLM, Ollama, OpenRouter) therefore leave some values Not known, which you can set by hand. Each measured value shows how it was reached. Only chat models are measured, never image, audio, video or embedding models. A measurement costs a few hundred tokens; its requests are recorded as platform usage with client janus-capability-probe, charged to no one’s quota and hidden from the request log like other internal calls. Models that were already enabled before an upgrade are not measured on their own: use Measure enabled models on Administration → Models, where you can also turn measuring on enable off. What the provider or you have already said is never measured again, and your values always win. Audit log: model_capabilities_probed, capability_probe_setting_changed.',
        ],
      },
      {
        heading: 'Your own plans: what each model takes',
        body: [
          'Models from a plan you connected on the Subscriptions page (my/<provider>/<model>) have their own Capabilities, kept for your connection only: what you set or measured is never shown to, or used for, anyone else, because plans differ by account. Open them with Capabilities beside a model under Your models on the Subscriptions page, or on the model’s card under On your own plans on the Models page.',
          'Each value says where it comes from. Assumed for <vendor> plans: Janus ships a short table of what each plan vendor documents for its models through the route Janus uses (for example ChatGPT plan models take images but no sound or video, because the ChatGPT route cannot carry them; Grok 4 models take images; GitHub Copilot and Mistral say it per model in their own lists, so nothing is assumed for them). Reported by <vendor>: what the vendor’s own model list says, read when you connect, when you refresh models and at each background check. Measured <date>: what your Measure found. Set by you: your own Yes or No, which beats everything else; Use default returns the value to the automatic one. A value nobody has given is Not known.',
          'Chat uses these values like an organization model’s: it sends a picture, sound or video straight to a plan model only when the answer is Yes, and otherwise describes or transcribes it first. The thinking levels in Chat’s settings come from the same place.',
          'Measure sends up to 30 small requests to the model through your own plan, the same checks Janus runs on organization models (a test picture, a spoken number, a one-second video, a test function, thinking). They count against your plan’s limits and cost your organization nothing; they are hidden from the request log like other internal calls. Only chat models are measured, a model can be measured once every 10 minutes, and what the vendor reported or you set is not measured again. Janus does not measure plan models on its own, because every plan vendor counts the requests. Audit log: subscription_capabilities_set, subscription_capabilities_measured.',
        ],
      },
      {
        heading: 'Prices',
        body: [
          'Token prices are per million tokens. Every model carries up to five token rates: input, output, cached input, and — for providers that bill prompt-cache writes, such as Anthropic — 5-minute and 1-hour cache-write rates. Input tokens are the whole prompt for every provider; the cached and cache-written parts of it are billed at their own rates and the rest at the input rate. Images, video, speech and other non-token work are priced by price lines (per image, per second, per 1M characters and so on), and when the provider quotes the cost of a call, that quote is the cost.',
          'A model cannot be enabled without a rate card (except in local-only mode, where costs are not tracked). Automatic metadata can supply supported prices; unknown prices are distinct from explicitly free prices. An explicitly saved $0 rate card counts: self-hosted models can be enabled free of charge, and their usage is attributed at $0.00.',
        ],
      },
      {
        heading: 'Context windows',
        body: [
          'Each model in the catalog shows its context window — the maximum number of tokens it accepts as input, reported as context_window (in tokens) in the API. Discovery refreshes it from the upstream, then an exact reference for that provider. In Admin → Models → Edit, administrators can override the context window, or choose Use automatic to reset it; prices are edited in the same panel as price lines (below).',
          'A dash means the context window is not recorded (context_window is 0), not that the model has none. Direct API calls are never rejected or truncated on this value, but auto-routing skips a model a request would not fit (about four bytes per token of text, plus a flat allowance for each inline picture or file), and Janus Chat drops the oldest messages of a long chat, and shortens long web pages and files a reply reads, to fit it.',
        ],
      },
      {
        heading: 'Health and error rate',
        body: [
          'Each model card on the Models page carries live health. The badge mirrors what administrators see under Admin → Upstreams: Healthy with the last probe latency when the provider answered, Down when the last probe failed (the card is tinted red and names the error) or when every one of at least 3 requests in the last ten minutes failed upstream, Degraded when at least 10% of recent requests failed, and No data when the upstream has not been probed and nothing has been requested yet.',
          'Errors (10 min) is the share of requests to that model over the trailing ten minutes that failed on the provider side — a 5xx response or the provider being unreachable or rate-limiting the gateway. Requests Janus refused on policy grounds (quota, grant, blocking rule) are not counted on either side of the ratio, so your own quota does not make a model look unhealthy. The API reports the same figures on GET /api/v1/models as request_count_10m, error_count_10m, error_rate_percent, upstream_reachable, upstream_last_latency_ms, and health.',
          'A model marked Down will fail requests until the upstream recovers; if it stays down, contact an administrator rather than retrying in a loop.',
        ],
      },
    ],
  },
  {
    slug: 'guides/quotas',
    title: 'Quotas and limits',
    summary: 'What a quota measures, when it resets, and what happens on breach.',
    group: 'User guide',
    sections: [
      {
        heading: 'What is measured',
        body: [
          'A quota caps one of: input tokens, output tokens, spend, or request count. It applies to a person, a team, or a service token, optionally narrowed to one model or managed model. A team’s quota counts only requests made while working under that team (a team token or the Working under selector).',
          'Media quotas cap what you make, per kind: pictures (images made, picture spend), video (videos made, video minutes, video spend), sound — speech, music and sound effects — (clips made, sound minutes, sound spend; what Read aloud and a voice call say counts by minutes and spend, not as clips), and transcription (minutes of audio turned into text, transcription spend). They only apply to requests that make that kind of media: a full picture quota never stops a chat. A request that would go over is refused before anything is made, for example asking for 4 images when 2 are left. What counts is what was actually made: the images that came back, the length of the finished video, the length of the sound.',
          'Input tokens are the whole prompt, as providers bill them: fresh input plus cached tokens plus prompt-cache writes, so all of them count toward an input-token quota. Spend quotas count each part at its own rate.',
          'When several quotas apply at once they combine with AND — the most restrictive one decides.',
        ],
      },
      {
        heading: 'Windows',
        body: [
          'Calendar windows (per day, per week, per month) reset on UTC boundaries. Rolling windows (24 hours, 7 days, 30 days) slide continuously, so the oldest usage drops out as time passes.',
        ],
      },
      {
        heading: 'On breach',
        body: [
          'You are warned at 80% and again at 95% by default; an administrator can configure different warning percentages per quota rule. Warnings for a personal quota go to you; warnings for team and service-token quotas, and every breach, go to administrators. When the limit is reached, the next request is refused with HTTP 429 and a reset_at timestamp. For rolling windows reset_at is the latest time; capacity comes back gradually as older usage leaves the window.',
          'By default a request already in flight is allowed to finish, and the overage is recorded — which is why administrators are advised to set limits with headroom. A quota can instead be set to hard-kill; while any hard-kill quota applies to a request, its stream is cut as soon as any of your limits is crossed.',
        ],
        code: {
          language: 'json',
          code: `{
  "error": {
    "message": "Your per day quota of 1000000 input tokens has been used up. Access resumes at 2026-08-16T00:00:00Z.",
    "code": "policy.quota_exceeded",
    "type": "rate_limit_error",
    "reset_at": "2026-08-16T00:00:00Z",
    "retry_after": 34200
  }
}`,
        },
      },
    ],
  },
  {
    slug: 'guides/reports',
    title: 'Reports',
    summary: 'Build, run, schedule and share reports on usage, spend, reliability and safety.',
    group: 'User guide',
    sections: [
      {
        heading: 'What you can report on',
        body: [
          'Open Reports under Usage. Everyone can report on their own activity; a team lead on the teams they lead; administrators on any team or the whole organization. Reports read the request log and never include prompts or replies.',
          'The Library lists templates by category (Spending and budgets, Usage and adoption, Reliability and performance, Security and governance, Data quality, Organization templates), with search. Besides usage and spend reports there are a spend forecast against budgets and spending limits, chargeback by cost center, project or team (with an invoice-style PDF), provider reliability against availability and latency targets, and the impact of moving from one model to another. Administrators also get security and safety findings and unused credentials. Finance reports are not offered when costs are hidden.',
        ],
      },
      {
        heading: 'Building a report',
        body: [
          'The Builder tab sets the period (rolling, calendar such as this or last month, or a custom range), time zone, up to three groupings, metrics, filters and sections. Top N keeps the largest groups and adds an Other row, so totals still add up. Calculated columns add up to 10 formulas over the report’s metrics, such as cost per request (cost_usd / requests); a value that cannot be computed shows as —. Compare with adds the period just before, the same period last year or a custom period, with the change for every group; rates such as success rate change in points.',
          'A saved report can ask questions when it runs (team, model, period). Duplicate copies a saved report or template as a new draft.',
          'The builder shows a live size check. A report that would read too many requests is refused before it starts, with a suggested fix (a shorter period, fewer groupings, narrower filters, or no comparison). Precision Exact reads every request instead of the hourly summaries and is limited to shorter periods.',
        ],
      },
      {
        heading: 'Running and reading',
        body: [
          'Runs wait in a queue that takes turns between people. While a report runs you see what it is doing, a progress bar and the time left; while it waits, its place in the queue. A run that fails says why and offers a fix; Retry appears only when trying again can help. You may have up to ten runs waiting or running at once.',
          'Long periods are answered from hourly summaries plus the partial hours at either end, so a month takes seconds. The result says how far the data reaches and how the figures were made.',
          'Large tables page from the server with sorting and search over every row. A report grouped by two fields can switch between Table and Pivot. Select a value in the Report data table to drill into it by another field (up to five levels, with breadcrumbs), to edit a report filtered to it, or, for administrators, to See requests in the request log. Downloads (CSV, Excel, PDF, JSON) of large reports are prepared in the background and kept for 30 days.',
          'Run again on a saved report’s run uses the report as it is saved now, so your later edits apply and a period such as Last 7 days counts back from today; the answers to its questions stay the same. On a drill-down level the breadcrumbs stay and are applied to the current settings. If they no longer fit (for example, the grouping you drilled into was removed), the whole report runs again and the page says so. A run without a saved report, or whose saved report was deleted, runs again exactly as before.',
          'Money: totals, charts and summaries show an amount under one cent as <$0.01 (a credit as -<$0.01); hover it for the exact amount. Zero stays $0.00. Per-request columns, such as cost per request, keep the exact amount. PDFs follow the same rule, and CSV and Excel downloads carry the exact number. Percentages within a point of 100 keep two decimals, so 99.95% never reads as 100%.',
        ],
      },
      {
        heading: 'Schedules, delivery and sharing',
        body: [
          'Schedules run a saved report daily, weekly or monthly in a time zone you choose. By default the owner gets an in-app notice. A schedule can also send each run to people, teams and groups by email (with the file attached when it is small enough, otherwise a link) and to webhook destinations an administrator approved (Slack, Teams or JSON). Failed sends are retried, and a schedule that keeps failing pauses until its owner resumes it.',
          'Share on a finished run shows it to the people, teams or groups you choose for a limited time; Shared with me in the Library lists what others shared with you.',
        ],
      },
      {
        heading: 'For administrators',
        body: [
          'Publish on a saved report makes it an organization template in the Library; Edit saves a new version and Unpublish removes it. Use template gives each person a copy fitted to what they may see: a scope they cannot use becomes a team they lead or their own activity, and filters on people or teams outside their access are removed.',
          'Administration → People & Usage → Report operations shows what is running and waiting, failures in the last 24 hours, how far the hourly summaries reach, and how long results are kept. Report delivery shows whether email is set up (JANUS_SMTP_*) and holds the delivery and sharing limits and the approved webhook destinations.',
          'Reports run on the gateway replicas by default. JANUS_REPORT_WORKERS, JANUS_REPORT_MAX_CONCURRENT, JANUS_REPORT_SCHEDULE_SLOTS, JANUS_REPORT_RUN_TIMEOUT and JANUS_REPORT_EXECUTOR tune them (see Environment variables); with the Helm chart, pass them under extraEnv. To run reports in their own pods, run a second Janus deployment with JANUS_REPORT_WORKERS above 0 and set it to 0 on the gateway replicas.',
        ],
      },
    ],
  },
  {
    slug: 'guides/streaming',
    title: 'Streaming responses',
    summary: 'How Janus relays Server-Sent Events and still counts tokens.',
    group: 'User guide',
    sections: [
      {
        heading: 'Transparent relay',
        body: [
          'Set "stream": true exactly as you would against the provider. Janus relays each event as it arrives, without buffering, so time-to-first-token is unchanged apart from the gateway’s own overhead. When a security policy checks responses, a small trailing window of text is held back until it has been scanned, and for child accounts Child Safety releases replies a paragraph at a time.',
          'Token counts come from the provider’s usage frames. For OpenAI-compatible, Ollama and Vertex upstreams Janus adds stream_options.include_usage to streamed chat and completions requests that do not set stream_options, so the counts are present. If a stream ends without them, Janus estimates output from the text it relayed.',
          'Other body changes — a renamed model’s native name, security redactions, routing or Child Safety instructions — are described on their own pages.',
        ],
      },
      {
        heading: 'Quotas during a stream',
        body: [
          'By default a stream that crosses a limit mid-flight is allowed to finish and the next request is refused. If an administrator set the quota to hard-kill, the stream is cut as soon as the limit is crossed.',
          'Because the HTTP status is already 200, a stream that is cut ends with a final data: {"error": …} frame carrying policy.quota_exceeded, policy.security_blocked, policy.response_too_large or upstream.stream_interrupted. Check the last frame for an error before treating the answer as complete.',
        ],
      },
    ],
  },
  {
    slug: 'guides/voice',
    title: 'Live voice calls',
    summary: 'Talk to a voice model over a WebSocket, with your Janus token.',
    group: 'User guide',
    sections: [
      {
        heading: 'What it is',
        body: [
          'A voice call is a live conversation: your program streams microphone audio and receives speech back while it is being made. Janus relays OpenAI’s two voice APIs and xAI’s Grok Voice for programs that call the API with a Janus token. To talk in the browser instead, see Voice calls in Janus Chat.',
          'All audio passes through Janus. Your program never receives a provider key or a client secret, and Janus never stores the audio.',
          'Voice is off until an administrator turns a voice model on, sets its price and grants it. Voice models are typed “Live voice”, so they are not offered as chat models.',
        ],
      },
      {
        heading: 'Connect',
        body: [
          'Change only the base URL and the key in your OpenAI client, as for any other call. Realtime models (gpt-realtime-…) and Grok Voice (grok-voice-…) are at wss://<your-janus>/v1/realtime?model=<model>. GPT-Live models (gpt-live-…) are at wss://<your-janus>/v1/live/sessions, and the first event, session.start, names the model.',
          'Send your token as Authorization: Bearer <token>. A browser session cannot open a call, so a web page has to go through your own server.',
          'Events and audio formats are the provider’s own. Managed models work: use the managed name, and Janus sends the provider its real one. The members of a pool must all be voice models of one provider.',
          'Your own SuperGrok or X Premium+ plan can take calls too. Connect it on the Subscriptions page, select grok-voice-latest there, and call the model my/xai/grok-voice-latest. The plan pays: the request log shows the call at no cost to your organization, and all of its limits and security checks apply. When the plan refuses a call you get an error; Janus never makes the call on another account instead. A ChatGPT plan can take calls only as an experiment that is off by default (see below). Mistral and GitHub Copilot plans do not offer live voice here.',
        ],
        code: {
          language: 'python',
          code: 'import asyncio, base64\nfrom openai import AsyncOpenAI\n\nclient = AsyncOpenAI(base_url="https://janus.example.com/v1", api_key="<your Janus token>")\n\nasync def main():\n    async with client.realtime.connect(model="gpt-realtime-2.1") as call:\n        await call.conversation.item.create(item={\n            "type": "message", "role": "user",\n            "content": [{"type": "input_text", "text": "Say hello."}],\n        })\n        await call.response.create()\n        async for event in call:\n            if event.type == "response.output_audio.delta":\n                play(base64.b64decode(event.delta))  # 24 kHz PCM16\n            elif event.type == "response.done":\n                break\n\nasyncio.run(main())',
        },
      },
      {
        heading: 'What a call may not do',
        body: [
          'Client secrets, WebRTC and SIP calls (/v1/realtime/client_secrets, /v1/realtime/calls and the like) are refused: they connect to the provider directly, past Janus.',
          'The model cannot change during a call. Only audio and text are relayed, not video. Settings and event fields Janus does not know are refused, as are GPT-Live’s Decisions delegation, the provider’s own tracing or storage of a call, resuming a call, and Grok’s replaced words, binary transport and Opus format. Tools that run at the provider are refused unless an administrator allows web search or MCP servers for voice; function tools, which your program runs, always work. A GPT-Live session can delegate to a text model only when you are granted that model at the same provider account; that model’s work gets its own row in the request log, and losing access to it, or using up its quota, ends the call. One event can be up to 16 MB and hold up to 50,000 values.',
          'A refused event answers with an error event carrying policy.voice_event_refused (or policy.model_not_granted), and the call goes on.',
        ],
      },
      {
        heading: 'When Janus ends a call',
        body: [
          'A call ends within a few seconds when your token is revoked, your account is disabled, your access to the model is removed or the model is turned off, and within about ten seconds when a quota is used up (whatever the quota says about finishing). It also ends at the longest call, after a long silence, when a security check blocks something said, and when the gateway replica is stopped.',
          'You then get an error event with the usual error fields, and janus: { call_ended: true, reason, discard_audio: true }, followed by the close of the connection. Stop playing at once and drop any audio you still hold. On Realtime calls an output_audio_buffer.cleared event says the same.',
          'Janus delivers speech at the speed it plays, about one second ahead, although Realtime models make it faster. So little is left to play when a call is cut.',
        ],
      },
      {
        heading: 'What it costs',
        body: [
          'Each call is one row in the request log, with its length, usage, cost and why it ended. GPT-Live is billed by the length of the session, silence included: Janus uses the provider’s closing figure, or its own clock when the provider sent none. Realtime models are billed by the tokens each answer reports; every answer counts the conversation so far as input again, mostly at the cached rate. Grok Voice is billed by the length of the session, measured by Janus’s clock because xAI reports the time only with each answer; in push-to-talk (turn detection off) only the speech sent and received counts. Each text message your program sends to Grok costs extra. When the provider never reported an answer’s tokens, the row says so; Janus does not guess them.',
          'The model that writes down what you say (transcription) and a model GPT-Live delegates to are priced as the models they are.',
          'The usage is saved every few seconds during the call. If a gateway replica is lost, another one records the call from the last saved figures.',
        ],
      },
      {
        heading: 'Your own ChatGPT plan (experimental)',
        body: [
          'People can talk on the ChatGPT plan they connected under Subscriptions, when an administrator allows it. This is experimental. OpenAI does not document this connection for other programs. It can change or end it at any time, and then these calls fail with a message that says so. Nothing else in Janus depends on it.',
          'Know the risk before you turn it on. OpenAI’s help for plan use in other apps covers open-source tools and personal projects that run locally, leaves out voice, and asks makers of paid or hosted apps to request access first. Its service terms allow ChatGPT’s voice output for non-commercial use only. OpenAI could limit or close an account that is used this way. Ask OpenAI before you offer this to other people.',
          'To allow it: Administration → Settings → General → Voice calls → Let people talk on their own ChatGPT plan. It is off by default. Personal subscriptions and the ChatGPT provider have to be on as well and, for Chat, personal plans in Chat. The plan’s voice is then the last entry under Voice calls in Tools & models. People covered by Child Safety never get it, and the FIPS edition does not contain it.',
          'The call costs the organization nothing. It uses the person’s plan allowance; OpenAI’s price list counts voice at $0.05 a minute against it, and the answers of the chat model are counted apart. Limits, security checks and quotas apply as to every call, and the request log shows the call at no cost. When the plan refuses a call, Janus says why and stops: it never uses the organization’s key instead.',
          'Programs name my/openai/gpt-live-1.1-codex in session.start at /v1/live/sessions. The voices are arbor, breeze, cove, ember, juniper, maple, sol, spruce and vale; audio is 24 kHz PCM16; session.delegation.type has to be client, because the plan’s voice asks your program for answers. session.update and session.instructions.append are not available.',
          'Network: OpenAI takes the speech of these calls only over WebRTC. Janus makes that connection itself, so neither the sign-in nor OpenAI’s addresses reach the browser. The Janus pods need outgoing connections to the internet on TCP 443 (UDP 3478 is used when it is open) and to api.openai.com and chatgpt.com. The media servers are plain IP addresses that change, and the traffic is not HTTPS: a firewall that filters by host name, or a network with only an HTTP proxy, blocks these calls.',
        ],
      },
      {
        heading: 'For administrators',
        body: [
          'Administration → Settings → General → Voice calls sets the longest call (60 minutes), the silence after which a call ends (5 minutes), calls at once per person or service token on all replicas (2) and per replica (50), and whether the provider’s web search and MCP servers are allowed (no).',
          'Prices: a GPT-Live model needs a price per minute (or second, or hour) of audio. A Realtime model needs token rates with the audio input, audio output and cached audio rates. A Grok Voice model needs a price per minute of audio and, for text messages, a price per generated item; without the second, calls with text messages show an unknown cost. xAI lists $0.08 a minute and $0.004 a message (docs.grok.com, December 29, 2026). Check them before you turn a model on: the Janus price catalog does not list every voice model yet. xAI’s own model list leaves its voice models out, so Janus adds grok-voice-latest and grok-voice-3.0 to every api.x.ai upstream, turned off like any new model. If you allow web search for voice, Grok does not say how many searches it ran, and the call’s cost shows as unknown.',
          'Security Gateway: both sides’ words are checked as the provider writes them down. The secrets, personal data and term checks read every word; prompt-injection and content-safety checks judge finished sentences beside the call. A match in block mode ends the call, whoever said it. When the classifier does not answer, what the caller says follows the check’s “fail” setting, and what the model says passes, as in chat. A call also ends if a check that blocks gets no transcript of what the caller said within 30 seconds. While a check reads what the caller says, the transcription takes no prompt or keywords. Part of the sentence can be heard before that, so a policy with “Refuse live voice calls” on, and any check in redact mode, refuses voice instead. Realtime calls get transcription turned on when a check reads what the caller says, which the provider bills.',
          'Captions: while a secrets, personal data or term check in block mode reads a call, the text of what is said is held until it was read, so a blocked term does not arrive as text. Audio is never held. The last word waits for the next one or a short pause (0.7 seconds), and the first words of a listed term or a number wait until it is clear they are harmless. The first words of a match of a regular expression can still arrive, and so can the first words of a term spoken with a longer pause inside it. Text does not wait for the checks that ask a model, with one exception: on a Realtime call under Child Safety, where text runs ahead of the speech, the model’s words arrive once they were judged. On GPT-Live they arrive as they are spoken. Nothing held is lost when a call ends normally.',
          'Child Safety refuses voice calls unless the age range has Talk in live voice calls on (see Child Safety). On such a call the age range’s instructions stand before your program’s own, in the session, in a single answer and for the text model a GPT-Live session delegates to. Your program can add instructions when it sets up the session but cannot remove these, cannot send system or developer messages or pictures, and cannot use tools that run at the provider. If an answer to schoolwork is given away, only that answer is stopped: an error event with janus.reason “withheld” and janus.call_ended false carries a short note, and the call goes on.',
          'Metrics: janus_voice_calls_active, janus_voice_calls_started_total by model, janus_voice_calls_ended_total by reason.',
          'A load balancer or proxy in front of Janus must allow WebSockets and connections as long as your longest call. When a replica stops it ends its calls and records them, so give it the usual termination grace period.',
        ],
      },
    ],
  },
  {
    slug: 'guides/chat',
    title: 'Janus Chat',
    summary: 'Chat with every model you can use, in the browser, metered and protected like API traffic.',
    group: 'User guide',
    sections: [
      {
        heading: 'Starting a chat',
        body: [
          'Open Chat in the sidebar. If it is not there, your administrator has turned Chat off or limited it to certain groups, teams or people; ask them for access.',
          'The model picker in the message box lists the models you can use while working under the current “Working under” selection, plus the chat models from your own connected plans under “Your subscriptions” (unless your administrator turned personal plans off for Chat). Your administrator decides how the picker is grouped and may give models friendly names, a short description and a Recommended badge. “Billed to” says who pays: the team or personal account you work under, or your own plan for a subscription model. New chats start on the model you last started a chat with, or on your organization’s default model if that one is no longer offered.',
          'Press Enter to send and Shift+Enter for a new line. Replies keep going if you close the tab; reopen the chat to see them. Stop (or Esc) ends a reply at once, also while a tool runs or a video is being made; the reply is kept as Stopped with what it had written, and the model is told you stopped it, so it does not answer that message again. Ctrl/Cmd+Shift+O starts a new chat, and / jumps to the message box. An unsent message is kept per chat while the tab is open.',
          'While a reply streams, the thread follows it until you scroll up to read; Jump to latest follows it again. Edit a message you sent, or regenerate a reply, to make a new version; the arrows under it switch between versions.',
          'After three replies, or once a chat has been quiet for 10 minutes, Janus gives it a short name in the background, once. By default the model that wrote the last reply names it, so the conversation goes nowhere it has not already been. An administrator can choose one model to name every chat, or turn naming off, in Administration → Chat → Tools → Chat names. A chosen model gets only what the person typed (the first and latest messages, trimmed), never replies, files or instructions; chats the Security Gateway had any finding on are not sent to it. Naming is a system task, so people don’t need access to the naming model. Naming asks the model not to reason (a title needs none). Chats you renamed and temporary chats are never named. Naming is a separate request, metered like the chat and shown in the request log as janus-chat-title; when it follows a reply its cost is added to that reply’s footer, and it does not count as a request toward rate limits or request quotas.',
        ],
      },
      {
        heading: 'Your models',
        body: [
          'Tools in the message box opens Tools & models. Under Your models you choose your own Chat, Images, Video and Music models (the last three appear when you have such models). They are your defaults in every chat for as long as they stay available to you. Automatic uses your plan’s model when you chat on a plan, otherwise the organization’s.',
        ],
      },
      {
        heading: 'Files, sound and video',
        body: [
          'Attach files with the paperclip, by dropping them on the message box, or by pasting an image. You can attach up to 10 files per message, each up to 20 MiB unless your administrator changed the limit. Files are checked by their contents: programs and archives are refused even when renamed, and so are images over 40 megapixels. Text files must be UTF-8. Files you attach but never send are removed after a day.',
          'Documents (PDF, Word and text files) are converted to text and sent in full with every message of the chat, so the box shows about how many tokens they add before you send.',
          'Images (PNG, JPEG, GIF, WebP) go to models that see images. Other models are told an image was left out, and the chat says so.',
          'You can also attach sound (MP3, WAV, M4A, OGG, FLAC, AAC, Opus) and video (MP4, MOV, WebM) and play them in the thread. A model that hears sound or watches video gets the file itself. Any other model gets a transcript of the sound, or a description of the video written by a model that watches video. This text is made once per file, and the reply shows Transcribed or Watched the video. Whether a model sees images, hears sound or watches video comes from what your administrator knows about the model; when that is not known, Chat sends a description or transcript instead.',
        ],
      },
      {
        heading: 'Instructions and thinking',
        body: [
          'The settings button in the chat header holds instructions for this chat, your own instructions for every chat (your name, tone, language, format), a Thinking level and your Memory. Thinking, your instructions for every chat and Memory are your settings for all your chats, new and existing (temporary chats too); only the instructions for this chat belong to one chat. Your organization’s instructions, set by an administrator, come first in every request, then yours, then this chat’s. The model sees them; the thread does not show them. They are stored encrypted.',
          'Janus also tells the model today’s date, in every chat and in voice calls: the day where you are, by your browser’s time zone, else by the time zone in your settings, else UTC. It comes after all instructions, and instructions win: a chat that is told to play the year 1890 stays there.',
          'An administrator can turn off for everyone your own instructions, the thinking choice, attaching files, temporary chats, deep research, Compare and any tool. Chat then shows that setting switched off with “Turned off by your administrator” and Janus does not use it, whatever you saved; your saved choice comes back if it is turned on again.',
          'Thinking is sent as reasoning_effort. The panel offers the settings the chosen model takes, from its capability record: its own levels (from Minimal to Maximum), Off only where Janus knows how to turn the model’s thinking off (its own switch, such as thinking disabled on Claude Haiku or enable_thinking on Qwen, is sent instead of an effort value), and nothing but Model default for a model without the setting. A model that always thinks says so and names its lowest setting, which is what Off becomes on it. When nothing is known about a model it offers low, medium and high. If you switch models, Janus uses the nearest setting the new model takes, and the note under a reply says when it was adjusted. Whether a model is handed your pictures, sound and video as they are, or as a description or transcript, also follows its capability record alone: when the record does not say, Chat sends a description or transcript, and never guesses from the model’s name.',
        ],
      },
      {
        heading: 'Tools',
        body: [
          'Web search can be done by the model’s own provider (Grok, OpenAI, Claude, Gemini) or by Janus. The switch Let Grok search by itself, under Web search in Tools & models, chooses for all your chats; it is there when your administrator allows it and the model can do it. The small numbers in an answer are links to its sources, listed below it.',
          'Tools, in Tools & models, lists what the chat’s model may use, with a switch for each: Web search, X search, Read web pages, Run code, Create images, Create files, Create videos, Create music, Memory, Search past chats and Ask questions. A model is offered only the tools its provider or Janus can actually run, and it decides when to use them. Your switches apply to all your chats: turn Read web pages off in one chat and it is off in every other chat and in new ones until you turn it back on. Every tool is on unless you switch it off or your administrator turned it off for everyone; such a tool is shown switched off with “Turned off by your administrator”. Deep research and Compare, under This message, apply only to the next message. If the model cannot use tools, the tray says so. If Child Safety is on for your account, some tools may be missing; a note under Tools says which.',
          'Web search and Run code run on the provider’s own servers for OpenAI, xAI, Claude and Gemini models; code never runs on Janus. X search searches posts on X and is offered to Grok models. Any extra fee the provider charges for a tool is included in the reply’s cost. Self-hosted and other models without a search of their own can search the web when your administrator has set up a search service. The reply shows what was searched and lists the sources it cited.',
          'Read web pages works with every chat model: give it a link and it reads the page. Claude and Gemini use their provider’s reader. Every other model uses Janus’s own reader, which opens only pages on the public internet (unless your administrator allowed more, for example an internal network) and reads the first 30,000 characters. The page is listed under the reply.',
          'Pages and search results that Janus fetches itself, and the text made from an attached sound or video file, are checked when Chat reads them, against your Security Gateway policy. What a provider’s own web search, X search or page reader (Claude, Gemini) finds is not seen by Janus and not checked; the answer is. One that contains instructions aimed at the assistant is withheld from the model, the reply says “Withheld something it read”, and the reply goes on.',
        ],
      },
      {
        heading: 'Making images, files, videos and music',
        body: [
          'Ask a chat model for a picture and it makes one in the same reply, up to four per reply. It uses your own image model if you chose one under Your models, otherwise your plan’s image model on a subscription chat, otherwise the organization’s.',
          'You can also pick a model from “Make images” in the model picker (it lists the image models you are granted under the current “Working under”). The message box then asks for a description; send it and the reply is the image. Generation takes from a few seconds to about a minute. Under the image are its size, a download link, the description the provider actually used, and what it cost.',
          'Images are kept in Janus, encrypted, so they stay after the provider’s own link expires; only you can open them, and deleting the chat deletes them (for good 30 days later, like the chat). You can switch back to a chat model in the same chat to talk about the image; the chat model is told an image was made, but does not see it.',
          'To change a picture, ask in plain words: “make the sky purple”, or “put the dog from the first picture on the beach from the second”. The model edits or combines pictures in the chat, ones you attached or ones it made, with your image model when it can edit, otherwise the first organization image model that can. A picture from an earlier chat can be used once Search past chats has opened it. Edits are metered like any picture, count toward the four per reply, and follow the Create images switch.',
          'When a model needs a detail to answer well (which environment, how often, which of two approaches), it can stop and ask you. The question appears as a card under its reply with a few choices, the recommended one first, and sometimes room to type your own answer. Pick and press Send answer, or just type a reply. Turn Ask questions off in the Tools menu for a chat, or for everyone under Administration → Chat → Tools. Not used when comparing models or in deep research.',
          'A model can hand you whole files, such as code, web pages, games, documents or data, up to 10 per reply and 2 MiB each. A complete HTML or SVG page in a reply becomes a file card too. A file card has Preview (in a sandbox with no access to Janus), Download and Copy, and code blocks have Download.',
          'A preview has no network access. The page is written by the model, and a model can be led by a web page, a document or a shared chat into writing a page that sends your conversation elsewhere when opened. Everything written into the page itself works: scripts, styles, images and fonts that are inline or data: URLs. Anything loaded from another host does not, including libraries from a CDN, and the page cannot send its frame to another site. When a preview tries, a notice under it names the host and nothing is sent. To run a page with network access, download it and open it yourself.',
          'Files stay part of the chat. Later in the conversation, any model you switch to can see the files made earlier: small text files are included in full, and it opens larger ones, and files you attached, by name when it needs them (shown as “Read a file”). So you can ask one model to check or change files another one made.',
          'With Create videos and Create music, a model makes short videos or music clips with the organization’s video or music model, or your own under Your models, at most two per reply. They play in the thread and can be downloaded. Each one is its own metered request: a video is billed like an image, a music track as one song. When the provider’s content filter refuses a music prompt (usually one that names a real artist or song), the Create music step says so and the model is asked to describe the style instead. A video can take several minutes; Chat waits up to 30 minutes for it. On a self-hosted video engine the length you ask for (1 to 20 seconds) is sent to the engine; some models make shorter clips, and the reply then says the real length.',
        ],
      },
      {
        heading: 'Memory',
        body: [
          'When you ask the assistant to remember something, it saves it to your memory and reads it in later chats; ask it to forget something and it removes it. A Memory updated note under the reply lists what changed, with a Manage memory button.',
          'Memory in the settings drawer lists everything saved. You can add, edit or delete entries, delete them all, or switch off Remember things across chats. Memories are encrypted and only you can see them; administrators cannot read them. Temporary chats never use or update memory, and an administrator can turn Memory off for everyone.',
        ],
      },
      {
        heading: 'Search past chats',
        body: [
          'When you refer to an earlier chat (“like we discussed”, “last week’s chat about the trip”, “the script you wrote me before”), the assistant can find it and read it, so you don’t have to repeat yourself. It searches your chat titles and messages by whole words, or lists your recent chats by date (days in your own time zone), then reads the chat it needs, page by page if it is long. It can also open that chat’s files: text files and documents as text, and pictures (a model that can see images looks at them, and can edit or combine them with a picture in this chat when Create images is on). Videos and music are described by name and size. The reply shows Searched your past chats or Read an earlier chat.',
          'Only your own chats are searched; never anyone else’s. The chat you are in, deleted chats and temporary chats are never searched, and a temporary chat is never added to the search. Search past chats is on by default: switching it off in the Tools menu turns it off in all your chats, or an administrator can turn it off for everyone under Administration → Chat → Tools.',
        ],
      },
      {
        heading: 'Voice calls',
        body: [
          'The button with sound bars, left of Send, starts a voice call: talk instead of typing. It is there when your administrator offers voice and a voice model is available to you. Your browser asks for the microphone the first time. Browsers only allow it on a page that starts with https://.',
          'A voice model does the talking; the chat model you picked gives the answers, with the tools you have switched on. “Let me check” means the question was passed to it. A short answer is said in full; of a long one you hear the main points, and all of it is in the chat. That is the same for every voice model.',
          'A chat has one voice call at a time. If one is open in another window or on another device, end it there first or start a new chat. If your connection was lost during a call, press Try again: Janus ends the call that was cut off and lets you back in within a few seconds, and what was said until then stays in the chat. You can type in the same chat elsewhere during a call: the call goes on after your message, and the chat model knows it.',
          'Some voices are put together by your administrator: one model writes down what you say, your chat model answers, and another model reads the answer aloud. You then hear the answer itself, sentence by sentence while it is written; code, tables and web addresses are only shown. Take your time: if you go on with your question before you hear an answer, the rest is added to the same message. Answer me after, under Tools & models, sets how long such a voice waits when you stop talking: a short, normal or long pause.',
          'Interrupt whenever you like: the voice falls silent, and work on an answer that you talked over is stopped. The panel shows whether it is listening, thinking or speaking, what is being said, and for how long you have been talking. Turn microphone off mutes you, and End call hangs up. The call also ends when you open another chat or leave the page.',
          'What was said is saved in the chat as normal messages, encrypted like the others, so you can read it, search it and go on by typing. Sound is never stored. What you heard, under a reply, shows how much of an answer was read out before the call went on; an interrupted remark of the voice keeps only what you heard. A call in an existing chat knows what was written before (the latest part of a long chat).',
          'Voice calls, under Tools & models, is where you choose the voice model and the voice. They are your settings for all your chats. The play button next to the voice lets you hear it say one sentence; press it again to stop. The first time takes a second or two and costs a little, well under a cent, billed like a call. Hearing the same voice again while the panel is open is free. A sample is not saved in any chat. Your ChatGPT plan (experimental) is there when your administrator allows it and you connected one; see Live voice calls. If you connected a SuperGrok or X Premium+ plan and selected grok-voice-latest on the Subscriptions page, it is offered as “(your plan)”: the plan then pays for the voice. If the plan cannot take a call, Janus says so and does not switch to a voice your organization pays for.',
          'A call is billed to the team or person selected under Working under: for its length with GPT-Live and Grok, for its tokens with Realtime models. With a voice your administrator put together, the call itself costs nothing: writing down what you said and reading the answer aloud are billed instead. Answers of your chat model are billed like any reply. The last message of a call shows its length and cost.',
          'On a phone the screen stays on during a call. If another app or a phone call takes the microphone, the call shows Paused; Continue takes it back.',
        ],
      },
      {
        heading: 'Read aloud',
        body: [
          'The speaker button under a finished reply, next to Copy, reads it aloud. Press it again to stop. It is there when your administrator offers voice and a text-to-speech model is available to you, also in Compare. One reply is read at a time, and reading stops when you start a voice call, open another chat or delete this one.',
          'Code, tables, formulas and web addresses are left out, and the small source numbers are not read. A few words the voice has no sound for are skipped. A reply that has nothing else says so. Replies that were spoken in a voice call, and pictures, videos and music without text, have no speaker button.',
          'Read aloud, in Tools & models, names the voice that reads. It is your voice for calls if that one is made of speech models. A live voice talks freely and cannot be relied on to read a text word for word, so another one reads then, and the panel says which voice to pick to choose how it sounds.',
          'A long reply is made in parts while you listen, so if you stop early you pay only for what was made. It is billed at the speech model’s price and shows in the request log as janus-chat-read-aloud, not in the cost under the reply. The sound is never stored, so reading the same reply again costs the same again.',
        ],
      },
      {
        heading: 'Deep research',
        body: [
          'Deep research, under This message in Tools & models, has the model run many searches (up to 20), read the most relevant pages and write a cited report. It takes a few minutes. Choosing it is choosing web search: it searches even if you turned Web search, or the provider’s web search, off for your chats, and leaves those switches as they are. If your administrator or Child Safety leaves nothing that may search, it is shown switched off with the reason. The report is also saved on the reply as a Markdown file you can download, with its source numbers and the list of sources.',
          'It applies to the next message only and shows as a chip above the message box, which you can remove before sending. It needs a chat model and cannot be combined with Compare.',
        ],
      },
      {
        heading: 'Comparing models',
        body: [
          'Compare, under This message in Tools & models, sends your message to two or three chat models at once and shows their answers side by side, each with its output tokens, cost and time. Each model is billed for its own reply, and Stop stops all of them. Image models cannot be compared.',
          'The first model you pick is marked Preferred, and the chat goes on from its answer. Choose Prefer this answer under another reply to continue from that one, with its model, instead; the other answers stay as versions you can switch to. Compare stays on until you remove its chip above the message box.',
        ],
      },
      {
        heading: 'History, pinning and temporary chats',
        body: [
          'Chats are listed by date with pinned chats at the top. Each row has a menu to rename, pin or delete; double-click a title to rename it. When you delete a chat it disappears at once and a reply still being written in it stops; Janus removes it and its files for good 30 days later. Search finds chats by whole words in titles, messages and attached documents.',
          'A Temporary chat (the toggle in the header of a new chat) is never listed or searchable, and is removed once it has been idle for as long as your administrator set (a day by default; hover the toggle to see the current setting), or right after you delete it. It never uses or updates memory, and starting one does not change the model new chats start on. It still goes through the gateway and is metered like any other request.',
        ],
      },
      {
        heading: 'Saved prompts',
        body: [
          'Type / in the message box to pick a saved prompt; Enter or Tab inserts it, arrows move between them. A prompt can ask for values with {{name}}: you fill them in before it is inserted, and blank ones stay in the text to fill by hand. Manage your prompts from the prompts button in the chat header, or turn a message you sent into one with “Save as prompt”. Prompts are yours only and stored encrypted.',
        ],
      },
      {
        heading: 'Sharing and exporting',
        body: [
          'Share & export in the chat header makes a read-only link that anyone signed in to this Janus who may use Chat can open. The link shows the chat as it was when you made it; your instructions, tokens and costs are left out. Stop sharing removes the copy straight away, and deleting the chat ends all of its links. Temporary chats cannot be shared.',
          'Export downloads the messages you see as Markdown or JSON (with the model, tokens and cost of each reply, this chat’s instructions, and files by name), or opens the print dialog so you can save a PDF. Your administrator can turn share links or export off; printing is always available.',
        ],
      },
      {
        heading: 'Cost before you send',
        body: [
          'While you type, the message box shows about how many input tokens the next message sends and, for priced models, what that input costs. Every message re-sends the conversation, which is why long chats and large files cost more per message. The reply is billed on top at the model’s output rate; models from your own plans show tokens only. If a quota you are under is close to its limit or used up, a line above the box says so and when it resets.',
          'The tokens and cost under a reply cover the whole reply: every tool and research round, images, video, music, transcripts and descriptions it made, and the chat’s title. The chat header shows what this chat has cost so far — every reply, including other branches and Compare answers — and how much of the model’s context window it fills. When the conversation no longer fits, the oldest messages are left out of the request, and the thread says how many earlier messages were not sent. When the pages and files a reply reads do not fit, the longest are shortened, and the model is told so.',
        ],
      },
      {
        heading: 'What the notes under a reply mean',
        body: [
          'Each reply shows the model that answered, tokens in and out, cost, speed and a link to its row in the request log. A short note appears when something worth knowing happened: an auto-routing router or alias answered with a different model (and why), a fallback model answered, Janus adjusted the thinking level, a security policy flagged, redacted or stopped the reply, or Child Safety’s tutor held back the answer. A reply a policy declines is shown as a calm notice, not an error.',
          'In the request log, a reply’s first call has the client janus-chat; its extra calls are janus-chat-tool (tool rounds), janus-chat-research (deep-research rounds), janus-chat-media (images made by a tool, video, music, transcripts and descriptions) and janus-chat-title. A voice call is one row with the client janus-chat-voice, a voice sample played in the settings one with janus-chat-voice-sample, and each part of a reply that is read aloud one with janus-chat-read-aloud. All calls of one Chat conversation carry the conversation as X-Janus-Session, so auto-routing keeps the conversation on one route. When you stop a reply, its calls that had not finished show as Stopped (status 499, code request.stopped), not as errors.',
          'Tool use is shown with the reply: what was searched and the sources, pages read, code that ran, images, files, videos and music made, sound transcribed or video watched, memory changes, and earlier chats searched or read.',
          'Administrators cannot read chats. Messages, instructions and files are encrypted at rest. Administrators set up Chat in Administration → Chat; see Setting up Janus Chat.',
        ],
      },
      {
        heading: 'Install Janus as an app',
        body: [
          'Janus can be added to a phone’s home screen or installed from the browser, and then opens full screen like an app. On a phone or tablet, from your second visit, a small Install Janus card offers it (on iPhone and iPad, in Safari: tap Share, then Add to Home Screen); Not now hides it for 30 days. It is never shown in Chat or once Janus is installed. Without a connection the app says you’re offline. When a new version is ready, Janus offers Reload.',
          'Installing needs Janus served over HTTPS with a certificate the browser trusts. Administrators can hide the offer with Offer to install Janus as an app in Administration → Settings → General → Feature flags; people can still add Janus from the browser menu.',
        ],
      },
      {
        heading: 'When something is missing',
        body: [
          'Chat shows a tool or a button only while a model that can do the job is available to you. If making pictures, videos or music, voice calls, Compare or Deep research is gone, the model behind it is not responding or is no longer yours to use. It comes back by itself, and pictures and files already in your chats stay.',
          'A chat model marked Not responding cannot be picked for the moment. If it is the model of the chat you are in, what you type stays in the box: pick another model to go on, or wait. An open page notices within about a minute when the model is back.',
        ],
      },
    ],
  },
  {
    slug: 'admin/chat-web-pages',
    title: 'Chat web pages',
    summary: 'Which web pages chat models may open: the public internet by default, or your intranet on offline networks.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Default',
        body: [
          'When a chat model opens a link (read page, deep research), Janus fetches the page for it. By default only the public internet, on ports 80, 443, 8080 and 8443, verified against the system roots, connected directly. Private networks and internal names are refused.',
          'This server itself, link-local addresses (including cloud metadata at 169.254.169.254), multicast and unspecified addresses are never opened, whatever is set.',
        ],
      },
      {
        heading: 'Administration → Chat → Web pages',
        body: [
          'Administrators set the same rules in the console, under Administration → Chat → Web pages: Private networks and internal names, Only these networks and Never these networks (IP addresses or CIDR blocks such as 10.20.0.0/16), Only these sites and Never these sites (each name covers its subdomains), Ports, HTTPS only, Certificates trusted and a Web proxy. They are stored in the database and apply on every server within a few seconds, without a restart. Rules in use now shows what applies.',
          'Each entry is checked when you save, and a mistake is refused with the field and the entry named (not a CIDR block, not a domain name, not a port from 1 to 65535). Loopback, link-local and metadata ranges cannot be listed. The proxy address is stored encrypted, shown without its password, and recorded in the audit log only as a fingerprint; every other change is audited in full.',
          'A JANUS_WEB_* variable set when Janus started wins over its field, which the console shows locked (“Set by JANUS_WEB_ALLOW_NETWORKS when Janus started”), so an existing install keeps its behavior. Remove the variable and restart to edit that field in the console.',
        ],
      },
      {
        heading: 'Startup options',
        body: [
          'Set as environment variables (with the Helm chart, under extraEnv); each one set wins over its field under Administration → Chat → Web pages.',
          'JANUS_WEB_ALLOW_PRIVATE=true also opens private networks (10/8, 172.16/12, 192.168/16, 100.64/10, fc00::/7) and internal names (intranet, *.local, *.internal, *.lan, *.svc): for offline networks.',
          'JANUS_WEB_ALLOW_NETWORKS / JANUS_WEB_DENY_NETWORKS: only, or never, these IP ranges. JANUS_WEB_ALLOW_DOMAINS / JANUS_WEB_DENY_DOMAINS: only, or never, these sites (each matches its subdomains). Deny always wins.',
          'JANUS_WEB_ALLOW_PORTS replaces the standard ports. JANUS_WEB_HTTPS_ONLY=true refuses http:// pages.',
          'JANUS_WEB_PROXY sends every page read through that proxy, with no direct fallback; the proxy then decides where names lead.',
          'JANUS_WEB_TLS_TRUST: system (default), custom (system roots plus the trust store: DoD roots, JANUS_CA_BUNDLE, JANUS_CA_DIR and certificates uploaded under Settings → Certificates), or custom-only (only sites signed by the trust store’s CAs). Certificate changes apply without a restart, and page reads run the revocation check when JANUS_TLS_REVOCATION is on.',
        ],
        code: {
          language: 'yaml',
          code: `extraEnv:
  JANUS_WEB_ALLOW_PRIVATE: "true"           # offline network: open the intranet
  JANUS_WEB_ALLOW_DOMAINS: docs.enclave.example
  JANUS_WEB_TLS_TRUST: custom-only          # CAs from Settings → Certificates or JANUS_CA_DIR`,
        },
      },
    ],
  },
  {
    slug: 'admin/chat',
    title: 'Setting up Janus Chat',
    summary: 'Who can use Chat, which models it offers, its tools, and the instructions every chat starts with.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Turning Chat on',
        body: [
          'Janus Chat is on for every new install and was turned on for every install upgraded to 2026.11.2, when it left preview. There is no startup setting for it: JANUS_CHAT_PREVIEW is no longer read, and Janus logs a warning at startup if it is still set.',
          'Administration → Chat → General → “Janus Chat is on” turns Chat off for everyone without a restart. While it is off, Chat is hidden from the menu, its pages say it is turned off (administrators get a link back to this switch), and shared chats do not open. Nothing is deleted: turning it back on restores every conversation. Administrators configure Chat but can never read anyone’s chats, memories or files.',
        ],
      },
      {
        heading: 'General',
        body: [
          'Default model is what a person starts with until they pick their own; left on First available model, it is the first model in the picker. Instructions for every chat (up to 8,000 characters) are sent first in every conversation, before each person’s own instructions. Suggestions on the empty chat screen are up to 8 starter prompts of up to 200 characters each.',
          'After the instructions and memories, Janus adds one line with today’s date to every request of a chat model. It is the day only, never the time, and the last thing before the conversation, so what a provider keeps of the request (prompt caching) is lost at most once a day.',
          'Under What people can use, every feature people can use or set is on by default and can be turned off for everyone; off wins over a person’s own setting, Chat shows the switch off with “Turned off by your administrator”, and Janus refuses it. Sending: Attach files, Deep research and Compare. Personal settings: Their own instructions (off sends only the organization’s instructions; what people saved is kept, unused) and Choose thinking effort (off: every model thinks at its own default). Chats: Share links, Export, Personal plans in Chat and Temporary chats. Tools, Memory and Search past chats are switched on the Tools tab.',
          'Share links lets people share a read-only copy of a chat with others signed in to this instance; turning it off stops new links, and links already made keep working until their owner stops sharing or deletes the chat. Export lets people download chats as Markdown or JSON; printing stays available either way. Personal plans in Chat lets people chat with their own connected vendor plans (ChatGPT, Grok…); those are paid by their owner, show $0, and still count in usage and reports. Turned off, plan models leave the picker and are refused.',
          'Keep temporary chats for sets how long an idle temporary chat is kept before it is deleted: 1 hour, 6 hours, 1 day (the default), 3 days, 7 days or 30 days.',
        ],
      },
      {
        heading: 'Features people do not see',
        body: [
          'Chat shows a feature only while something can serve it for that person: a model that is enabled, granted to them (or on their own plan), not hidden from Chat, allowed by Child Safety, and responding. That goes for making and editing pictures, videos, music, attached sound, voice calls, web search through your search service, deep research and Compare. When nothing can serve a feature its control goes, also on pages that are open, and it comes back by itself.',
          'A model is not responding once its upstream has failed three checks in a row, the point where administrators are alerted. One check that succeeds brings it back, and a new address or key, or turning the upstream off and on, starts the count over. All replicas share the count. A pool, or a name that several upstreams serve, responds while one of them does. A default that does not respond is passed over for the next model a person may use; your choice is kept and used again once it is back. Chat models that do not respond stay in the picker, marked Not responding, and cannot be picked; Chat refuses a message for one at once. The search service counts by the same rule, from the searches people make. While it fails, Janus tries one search a minute.',
          'Not available in Chat right now, at the top of Administration → Chat → General, lists what nobody can have from the organization’s models, and defaults that are passed over. Each line gives the reason (not enabled, granted to nobody, not responding, no search service) and a link to the page where you can put it right. Features you turned off yourself are not listed.',
        ],
      },
      {
        heading: 'Models',
        body: [
          'The Models tab lists every model granted to someone, and how it appears in the Chat picker. People only ever see the models they are granted. In Chat hides a model from the picker and Chat refuses it; it stays usable through the API. Category (General, Fast, Reasoning, Coding, Vision, Local & private, Creative) becomes the model’s group in the picker, Order (0–999) sorts it, lower first, and Recommended adds a badge.',
          'Whether Chat sends a model the images, sound and video people attach comes from the model’s capabilities (Takes in: Images, Audio, Video), not from this tab: open Administration → Models, Edit the model, and use Change on its Capabilities. Measure now on the same panel checks whether the model sees images, hears sound and watches video, sending a small test file of each the way Chat sends attachments; a model that answers correctly is recorded as Yes, one whose provider refuses the file as No, and anything else stays not known. Where Janus has no way to send sound or video to a model (Anthropic, Bedrock), nothing is measured for them. A model whose value is No, or not known, gets a note, a transcript or a description instead (see Tools); Chat never guesses from a model’s name. For a self-hosted model served under your own name, for example a vision model on vLLM, set Images to Yes or measure it so attached images reach it. Earlier answers set on this tab were moved to the models’ capabilities as administrator values when Janus was upgraded.',
          'The friendly chat name (up to 60 characters) and description (up to 200) are set per grant, with Chat name and description on a grant row in Administration → Gateway → Grants, so the same model can read differently for different teams. When several grants apply, the most specific one with a name or description wins; reports keep the catalog name.',
        ],
      },
      {
        heading: 'Tools',
        body: [
          'Tools from the model’s provider (Web search, X search, Read web pages, Run code) are on by default. Web search, X search and Run code run on the provider’s own servers, and only for models whose provider offers them; any extra provider fee is included in each reply’s cost. Read web pages works with every chat model: Claude and Gemini use their provider’s reader (not when you turned off Let a model’s provider search the web and X, and open pages; for a child only when the age range allows it), and every other model uses Janus’s own, which opens only public internet addresses, fetches up to 5 MB and reads the first 30,000 characters (the Web pages tab sets what else it may open). Switching a tool off here turns it off for everyone and shows it switched off in everyone’s tray; people can also turn any tool off for all their own chats.',
          'Create images (Let chat models make images) lets any chat model make pictures. Image model for Create images is used when the chat is not on a personal plan with its own image model; left empty, it is the first image model the person may use, billed to their Working under.',
          'Create files, Memory, Search past chats, Ask questions, Create videos and Create music are run by Janus for any chat model that can call tools. Search past chats lets a model find and read the person’s own earlier chats and their files (never anyone else’s; temporary chats are never searched). Video model and Music model choose the models for videos (xAI Grok Imagine, Google Veo, OpenAI Sora) and music (Google Lyria); left empty, the first one the person may use. Videos and music are their own metered requests, billed like images; files, memory and past chats cost nothing extra. The video and music settings need a video or music model that is enabled and granted.',
          'Transcribe sound with picks the speech-to-text model that turns attached sound into a transcript for models that do not hear it. Describe videos with picks a model that watches video (its capabilities say Video: Yes) to describe attached videos for models that do not watch them; without one, a video’s sound track is transcribed. Both are made once per file.',
        ],
      },
      {
        heading: 'Voice calls',
        body: [
          'People see the voice button once a voice model is turned on, priced and granted to them (see Live voice calls for prices and limits), unless Voice calls in Administration → Chat → General is off. Turning it off removes the button for everyone and ends running calls within a few seconds.',
          'Voice models people may talk to limits the choice; with every model ticked, new ones are offered too. Default voice model and Default voice apply until a person picks their own. The play button next to Default voice says one sentence in that voice, also before you save; as with the other tests in the console, an administrator needs no grant for the model. The limits, quotas and security checks of a call apply to samples, a person can play 10 a minute, and one that is running counts among their calls. The person’s chat model gives the answers, with its tools, grants, quotas and security checks, whichever voice model talks. Voices of people’s own xAI plans are not in this list: they are offered while Personal plans is on for Chat and xAI plans are on for the organization.',
          'All sound goes through Janus: the browser never gets a provider key and never connects to the provider. The limits, the security checks and the shutdown of Live voice calls apply here too, and people covered by Child Safety get no voice button unless their age range allows live voice calls. On such a call their words and the answers are judged as in typed chats, and a call that is ended says why in the chat too. A policy that refuses live voice refuses it in Chat as well.',
          'The Voice calls switch also turns on Read aloud, the speaker button under a finished reply. It needs a text-to-speech model that responds: the one of a voice made from your own speech models (next section), or one the person is granted or has on their plan. A live voice model is never used, because it can change the words. The person’s own voice reads if it is made from speech models. Otherwise a voice from your own speech models comes first, then a text-to-speech model the person may use, and in both a model at an address inside your network goes before a provider that charges. OpenAI’s tts-1, tts-1-hd and gpt-4o-mini-tts, which OpenAI turns off on January 6, 2027, are used last. A long reply is made in parts while it is read, so stopping early costs only what was made. Each part is a request to the speech model with its quotas, security checks and price, whatever unit that price has: characters, minutes, tokens the provider reports, or requests, where each part is one. The parts count toward Sound minutes and spend, not toward Sound clips made. The request log lists the parts as janus-chat-read-aloud with the reply they belong to, and does not count them as requests of their own. The sound is not kept.',
          'Voice calls only open from the address in JANUS_PUBLIC_URL, so set it to the one people use, with https. A proxy in front of Janus must pass WebSockets and the Origin header through.',
        ],
      },
      {
        heading: 'Voices from your own speech models',
        body: [
          'A voice call does not need a live voice model. Under Administration → Chat → Voice calls, Add a voice puts one together from two models: Speech to text writes down what the person says, the chat model they picked answers with its tools, and Text to speech reads the answer aloud. Both models can run on your own servers or at a provider, and you can mix them. People see the voice by its name beside the live voices, and it can be the default.',
          'To set it up on your own servers: 1. Run a speech-to-text and a text-to-speech engine (see Self-hosted engines → Speech engines for voice calls). 2. Add each as an upstream, enable its model with a price, and check that the model’s type is speech to text or text to speech. 3. In Administration → Chat, choose Add a voice, give it a name, pick the two models and a voice, and press the play button to hear it. 4. Save, then start a call in Chat.',
          'Speech to text works in two ways. A model that listens live gets the speech while the person talks, so the words are there when they stop: Voxtral Realtime on vLLM, and OpenAI’s live transcription models. Every other model gets a recording after each pause, which takes a little longer. Janus knows the live models by name; tick This model can listen live for one it does not know. If the live connection fails, Janus sends the recording instead, and the call goes on. It does the same when a live model takes speech and writes nothing within 10 seconds, for the rest of that call. Speech from the text-to-speech model is played while it is made when the engine sends it that way, otherwise sentence by sentence. Speech that stops coming for 10 seconds is given up, and a sentence the voice has no sound for is skipped: the person is told, and the next sentence follows. After two sentences in a row without sound the rest is only in the chat. Chat models that do not stream work too; the voice then begins when the whole answer is there.',
          'Everything is read before it is heard: the person’s words get the checks of a typed question, and each sentence of the answer is checked before the text-to-speech model gets it. That is why these voices also work where a security policy refuses live voice. A blocked question or sentence does not end the call; the voice says that it is not allowed. Child Safety applies as in typed chats, and children need Talk in live voice calls here too.',
          'Everyone who may use Chat can use these voices without access to the two models, and only for calls and Read aloud. Quotas, budgets and prices of the two models apply to each request. The request log shows a call as one entry that costs nothing (janus-chat-voice) and its requests: janus-chat-voice-listen, janus-chat and janus-chat-voice-speak. The last message of the call shows what its speech cost, listening and speaking; the answers are counted in the cost of the conversation, like typed ones.',
          'The voice begins after the first short part of the answer is written, so the delay is mostly the chat model’s own time to its first words. A fast chat model without long thinking makes the largest difference; then a live speech-to-text model; then a text-to-speech engine on a graphics card. For each answer Janus logs “voice: first sound of an answer” with the milliseconds since the person’s last word: transcript_ms, asked_ms, first_words_ms, first_sentence_ms and first_sound_ms.',
          'When nothing of the answer is ready 1.5 seconds after the person stopped, the voice says a short line: “Let me think about that.”, or “I’ll look that up.” while something is being looked up. After 15 seconds it says “Still working on it.” once, and then nothing more. A line stops as soon as the answer is there or the person speaks. It is not shown, not saved in the chat and not sent to the chat model. The lines are in the language of the app’s own text, which today is English only.',
          'Each replica has a voice make its three lines (about 60 characters together) when a call begins and keeps the sound for a day, for up to 100 lines. With a text-to-speech model that costs money they are billed like any other sentence: the request log lists them with the call that had them made, as janus-chat-voice-speak. If the voice cannot make a line, the call goes on without it.',
        ],
      },
      {
        heading: 'Who searches the web',
        body: [
          'Grok, OpenAI, Claude and Gemini models can search the web by themselves, at their provider. Grok also searches X there, and Claude and Gemini open pages with their provider’s reader. In Administration → Chat → Tools, Let a model’s provider search the web and X, and open pages says whether they may. It is on by default. Turned off, none of the three happens in Chat, for anybody: Janus’s own web search is used instead, or none if it is not set up; Janus opens the pages itself; and there is no X search, because only Grok’s provider can do that. It is about Chat only: requests through the API keep the tools they ask for. People find a switch of their own under Web search in Tools & models; it is about web search only, and is shown when you allow it and the chosen model can do it. The choice is made when Janus knows which model answers, so it also works behind routers, pools and managed models. A request never gets both searches.',
          'Turning Web search off turns off both. Janus does not see what a provider’s web search, X search or page reader finds, so a security policy that blocks prompt injection or unsafe content cannot check it before the model reads it. If you rely on such a policy for what models read, turn off Let a model’s provider search the web and X, and open pages: Janus then searches and opens pages itself, and the policy checks what it finds. The checks on what people write and on the finished answer work the same either way. For children, Janus searches unless their age range allows the provider’s search (Child Safety → Age ranges → Web search in Chat); the same switch decides about X search and about Claude’s and Gemini’s own page reader.',
          'An answer names who searched, for example Searched the web with Grok or Searched the web with Janus. If a provider refuses to search for a model, Janus searches in the same reply, if its web search is set up and allowed, and the reply says so; for the next 24 hours Janus searches for that model at once. If Janus cannot search either, the reply says that nothing was searched. Sources are numbered links in the text and a list under it, for every provider, and they stay in shared chats and exports. Under an answer from Google’s search, Google’s own search suggestions are shown, as its terms require. Google’s terms also say that such answers are for the person who asked; keep that in mind before you share one.',
          'The provider’s fee is part of the recorded cost: what the provider reports, else the model’s price per 1,000 searches, else the provider’s published price (per 1,000 searches on December 29, 2026: xAI $5, OpenAI $10, Anthropic $10, Gemini 3 $14). Free monthly amounts are not taken off. If no price is known, the request log says so. On personal plans it costs nothing extra.',
          'Some models search, but not with every thinking effort: Chat then sends the message with the next higher effort, for the people who chose the one refused, and the request log shows the change. Programs that ask for a provider’s search through the API are not affected by the switches in Chat.',
        ],
      },
      {
        heading: 'Web search for self-hosted models',
        body: [
          'Models whose provider runs no search (vLLM, llama.cpp, Ollama…) can search through a service you set up under Web search for other models. It is off by default, and also serves models that may not use their provider’s own search. Choose a search service: SearXNG (self-hosted and free; add json under search → formats in its settings.yml and enter its address), Brave Search, Exa or Tavily (paste an API key; it is stored encrypted and never shown again, and Remove key deletes it).',
          'Results per search is 3, 5 (the default), 8 or 10; more results give the model more to work with but cost more tokens. Test search runs a sample search with the values on screen before you save. Then turn on Use this search for models without their own. The status beside the heading shows whether search is in use, and with which service.',
          'To set search up with the deployment instead, run SearXNG next to Janus and pass its address in JANUS_CHAT_SEARCH_SEARXNG_URL (in the Helm chart, under extraEnv). At startup Janus turns search on with it once and shows it as Installed with Janus. It never replaces a search service you already use, and your later changes are kept across restarts.',
        ],
      },
      {
        heading: 'Who can use Chat',
        body: [
          'On Janus Business, Who can use Chat limits Chat to Everyone or to Only these groups, teams and people. Message for people without access (up to 300 characters) is shown instead of Chat; without one, they are told to ask an administrator. Administrators can always use Chat. People outside the restriction can still open share links others send them (read-only). Someone who loses access can still list and revoke the links they made, but cannot make new ones.',
          'On Community, everyone with an account can use Chat, and only the instance-wide on/off switch applies. A restriction saved under a Business license keeps applying after the license expires or the gateway is downgraded to Community; the Who can use Chat tab then shows a warning with Let everyone use Chat, which lifts it. Saving a new or changed restriction needs Business. Chat being turned off is always honored.',
        ],
      },
      {
        heading: 'Search index, audit and environment',
        body: [
          'Chat search stores keyed hashes of words, never the words. After changing JANUS_ENCRYPTION_KEY, rebuild the index with POST /api/v1/admin/chat/reindex. Every change to these settings is recorded in the audit log as chat_settings_updated; search API keys are never written there.',
          'JANUS_CHAT_AUTO_TITLE (default true) is the starting point for chat naming until an administrator chooses in Administration → Chat → Tools → Chat names; set false to start with naming off. JANUS_CHAT_MAX_UPLOAD_BYTES (default 20 MiB) caps one attachment, and never exceeds JANUS_STORAGE_MAX_OBJECT_BYTES. JANUS_CHAT_SEARCH_SEARXNG_URL is the address of a SearXNG installed with the deployment. Attachments and made files are kept in Administration → Settings → General → File storage.',
        ],
      },
    ],
  },
  {
    slug: 'admin/upstreams',
    title: 'Configuring upstreams',
    summary: 'Add a provider, discover its models, and price them.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Before you start',
        body: [
          'You need the provider base URL and a credential. Credentials are encrypted with AES-256-GCM using JANUS_ENCRYPTION_KEY before they touch the database, and only the first and last four characters are ever displayed again.',
          'Chat on Bedrock takes text, max_tokens, temperature, top_p and stop. Tools, pictures and other files, response_format and n above 1 are refused with 400 and the name of the field; full support is planned.',
          'AWS Bedrock and Google Vertex are paid cloud services: you supply your own account. Bedrock credentials are stored as ACCESS_KEY_ID:SECRET_ACCESS_KEY; Vertex takes the service-account JSON key.',
          'Choosing a provider fills in its documented base URL and a suggested name. Both stay editable: change the URL for a proxy or a regional endpoint, and name the upstream whatever you like. Self-hosted engines have no fixed address, so their field shows the engine’s default port as an example.',
          'A base URL that ends in an API version (…/v1, Google’s …/v1beta/openai) is used as the API root, the way the provider documents it for OpenAI clients; Janus appends /chat/completions or /models without adding another /v1. A base without one, such as https://openrouter.ai/api, gets /v1 added.',
        ],
      },
      {
        heading: 'Procedure',
        body: [
          '1. Administration → Gateway → Upstreams → Add upstream. Choose the provider type: it is immutable afterwards, because it determines how every stored model is addressed.',
          '2. Choose Create and discover models. Janus starts discovery right away and records what the provider reports. For a self-hosted engine (vLLM, llama.cpp, Ollama, TEI), check the server flags in “Self-hosted engines” first: they decide whether speed, cache savings and the context window are exact.',
          '3. Administration → Gateway → Models. New models arrive as “Pending approval” and are not served until you enable them. A model the upstream stops listing is marked stale. When a stale model is listed again it returns to the state it had before — enabled, disabled or awaiting approval — so a short gap in the listing never switches a model off for good. If an upstream that has enabled models answers with an empty list, Janus treats the check as failed and changes nothing; three failed checks in a row raise an “unreachable” alert. When one Janus replica cannot reach an upstream that another one reaches, the alert says so and names the replica. When enabled models stop being listed, administrators get a notification naming them.',
          '4. Open Edit to review automatic metadata and pricing warnings, set any overrides, then enable. A model cannot be enabled until it has a rate card ($0 is allowed for self-hosted models); unsupported tiers and per-image rates are never flattened into token prices.',
          '5. Administration → Gateway → Grants. Grant the model to a person, a group, a team, a service token, or everyone.',
        ],
      },
      {
        heading: 'Pricing from the Janus price catalog',
        body: [
          'Token rates are per million tokens; other units (per image, per second of video, per 1M characters, per request) are price lines, below. See “Pricing by modality” for how speech, transcription, image and video models bill. Janus ships a signed price catalog inside every release: prices per provider and exact model (aliases and dated snapshots included), plus defaults per provider and model type (chat, image, video, tts, stt, embedding, rerank, moderation, and with catalog format 2 music, realtime, ocr and search) for models it does not list by name. Every price carries the page it was read from and the date it was read. Discovery prices new and existing models from it when the upstream is the provider’s own endpoint (OpenAI, Anthropic, Google Gemini, xAI, Mistral, Groq, DeepSeek, Together, Fireworks, Cerebras, Moonshot) or Amazon Bedrock; self-hosted engines and proxies get no catalog price.',
          'Which price applies, highest first: the cost the provider quotes for the call itself (OpenRouter, xAI and others); a price an administrator set on the model; the price the provider’s model list publishes (xAI, OpenRouter, Together, Cerebras); the catalog entry for the exact model; the catalog default for the provider and model type; otherwise none — the model stays unpriced and measured units are recorded as measured but unpriced, never as free. The model editor shows each price’s source, for example “Janus price catalog 2026.11.16.1” or “… (default for tts)”.',
          'Some providers charge more once a prompt is long: the whole request is then billed at higher rates (for example above 272,000 input tokens on some OpenAI models). A model can carry those rates as price lines beside its rate card. In Admin → Models → Edit, the Prices section lists every line as a rate per unit (per 1M input tokens, per image, per second of video, per minute of audio, per 1M characters, per request), optionally only when a condition holds (prompt over a number of tokens, image quality, size or resolution, video resolution or sound). Each line says where its price comes from and when: Reported by the provider, the Janus price catalog with its version (or its default for the model’s type), or Set by you. Change a line to set your own price, Reset to automatic to go back, or Add line for a unit the model is not priced by; removing a line the provider or catalog prices keeps it as Not charged, after you confirm. Price history lists each change. The same lines are set through the API (price_lines on PATCH /api/v1/admin/models/{id}, for example rate_in_nanousd@prompt_over=272000; the five base token rates keep their rate_*_usd_per_mtok fields) and read from GET /api/v1/admin/models/{id}/price-history. Each line has the same effective date as the rates, and a past request keeps the lines of its day. A model without such lines is billed exactly as before. When the provider quotes the cost of each call (xAI, OpenRouter and others), that quote is the call’s cost and these prices only feed the estimate in Pricing accuracy.',
          'Per request: this price is added once for every request the provider answered, beside the tokens, pictures or other units. A request that Janus refused, a failed try at a member of a pool, a provider’s error and a request given up before the answer began cost nothing; an answer that was stopped or broke off counts. A video or another job counts once, when it is finished, however often it is looked at, and a call with a live voice model counts once. In a voice made from your own speech models, every request to one of them counts: each recording that is written down and each part that is read out. In a batch every answered line is a request, at the batch price. Embeddings for an engine that takes one text per call are as many requests as there are texts, because the engine answers, and bills, each one. Reading stored objects and counting tokens are not billed. Classifier runs cost their model’s price per request too, unless the decision model has a per-request fee of its own, which then counts instead. The price counts toward spend quotas and is part of what Janus sets aside for pictures, video and sound. A price of $0 per request marks a model as free. Requests recorded before a price was set, or before Janus billed by the request, keep their cost.',
          'Per 1,000 pages is the unit of text recognition (OCR). Janus has no endpoint for such requests, so nothing is billed by the page and Add line does not offer the unit. A price that is already there, from the catalog or set by you, stays and can be changed.',
          'Keep aligned to Janus price catalog (a switch in the Prices section of Admin → Models → Edit): an aligned model has no prices set by you, so its prices follow the catalog and change by themselves when the catalog changes, with a new Janus release or the daily refresh. Where the provider publishes its own price through its API, that price still applies, and the editor says so. New models start aligned. Changing, adding or removing a line on an aligned model asks first and turns the switch off when you save; turning it off changes no price. Reset to Janus price catalog shows every line before and after (lines that become unpriced or are removed included), then clears every price set by you, including rates older releases copied from the old rate cards, applies the catalog’s entry for the model (else its default for the provider and type), turns the switch on and records the change in the price history. When the catalog has nothing for the model the button says why and stays off. On the model list, Aligned or Custom prices shows under the input rate, and selected models can be reset or kept aligned together (Keep aligned only switches models whose prices stay exactly the same). On upgrade, Janus turns the switch on only for models with no price set by an administrator whose prices in force equal the catalog’s, so nothing billed changes. API: GET /api/v1/admin/models/{id}/pricing/catalog-preview for the before and after (changes nothing), POST /api/v1/admin/models/{id}/pricing/reset-to-catalog to reset, POST /api/v1/admin/models/pricing/catalog-preview and POST /api/v1/admin/models/pricing/reset-to-catalog for many, and catalog_aligned on PATCH /api/v1/admin/models/{id}.',
          'Daily refresh (opt in): Administration → Settings → License & updates → Price catalog, or JANUS_PRICE_CATALOG_REFRESH=daily. Janus then fetches the catalog once a day (with a random delay of up to an hour per replica) from https://janusedge.com/pricing/catalog.json, or from the URL set there or in JANUS_PRICE_CATALOG_URL, so a large internal provider can publish prices for many gateways. Nothing about the gateway is sent. A newer catalog is applied to every model’s catalog values; administrator and provider prices are never changed, and the update is written to the audit log with the number of prices changed. An environment variable, when set, wins and the setting shows as locked.',
          'Catalog format 2: with the default URL, Janus fetches https://janusedge.com/pricing/catalog-v2.json first and the format 1 file only when format 2 is not published (a format 2 file that fails its signature is an error, never a reason to fall back); a URL you set is fetched exactly as given, in either format. Format 2 adds model types (music, realtime, ocr, search), token rates per modality (rate_in_audio_nanousd, rate_out_image_nanousd and so on: audio, image and video tokens bill at their own rates, and fall back to the plain rates when a model has none), the conditions tier (service tier) and geo (where the provider ran the request) on token rates and unit prices, mode (realtime, batch, standard) and kind on unit prices, and new units: per generated item (price_item_nanousd@kind=song for a song), per second of audio, per 1,000 searches and per hour. Modifiers state a provider’s percentage: for example private inference at +40% is a ×1.4 modifier for tier private; a price the catalog lists for that tier always wins over the modifier.',
          'A catalog made for a newer Janus does not stop this one: prices it cannot read are skipped and counted, Janus logs one line per catalog version (“price catalog has N prices this Janus version does not understand; update Janus to use them”), and the Price catalog card says “N prices in this catalog need a newer Janus. Update Janus to use them.” This is not an error and not a health problem. A model whose prices were all skipped stays unpriced (recorded as measured but unpriced, never free) until Janus is updated.',
          'Signatures: a downloaded catalog must carry a valid Ed25519 signature in <url>.sig, made with a Janus key or a key listed in JANUS_PRICE_CATALOG_KEYS (base64 public keys, comma-separated). JANUS_PRICE_CATALOG_REQUIRE_SIGNATURE=false turns the check off so an offline site can serve a copy it edited; the settings card then shows a warning. In offline mode (JANUS_OFFLINE) the refresh stays off unless JANUS_PRICE_CATALOG_URL names a catalog the site hosts itself. cmd/janus-price-catalog builds, signs and verifies catalogs.',
        ],
        code: {
          language: 'bash',
          code: 'curl ${JANUS_PUBLIC_URL}/api/v1/admin/price-catalog/entries?provider=openai \\\n  -H "Cookie: ***"',
        },
      },
      {
        heading: 'Google Gemini',
        body: [
          'Choose Google Gemini (AI Studio key) and paste an API key from Google AI Studio. Janus talks to Google’s OpenAI-compatible endpoint, https://generativelanguage.googleapis.com/v1beta/openai, so chat, streaming, function calling, image input and embeddings use the OpenAI request format unchanged. Text to speech is not on that endpoint, so Janus translates /v1/audio/speech to Google’s own API (see “Pricing by modality”, Voice).',
          'Discovery lists the models the key can call, with their context windows. Live-API (realtime voice) models are left out because the OpenAI-compatible endpoint cannot call them.',
          'Gemini reports thinking tokens only in its total, and Google bills them at the output rate, so Janus meters output as total minus prompt: the request log and quotas match the bill. Implicit prompt-cache hits are recorded as cached input.',
          'Prices for Gemini models come from the Janus price catalog, including the higher prices for long prompts on 2.5 Pro and 3.1 Pro. Prices Google has announced to change on a date (for example 3.6 and 3.8 Flash on 1 January 2027) move when the catalog is updated: keep the daily refresh on or upgrade, or set the price yourself.',
          'For a Google Cloud project with a service account instead of an AI Studio key, use Google Vertex AI.',
        ],
      },
      {
        heading: 'Thinking settings and provider limits',
        body: [
          'Chat clients such as Open WebUI send the same settings to every model: a reasoning effort (none, minimal, low, medium, high, xhigh), a temperature from a preset, and tools. Providers each refuse a different part of that. GPT-6 Sol and Astra take low to xhigh only; Gemini takes none to high but not minimal or xhigh; Grok refuses none; Claude 5 refuses any temperature or top_p; GPT-5 and GPT-6 take only the default temperature and refuse function tools with a reasoning effort on chat completions.',
          'Janus fits the request instead of returning the provider’s error. When a provider refuses a setting and says what it refused, Janus changes it and sends the request again before anything reaches the caller (a refused request is not billed): a reasoning level becomes the nearest level the model takes, a refused sampling setting is left out, and a GPT-5 or GPT-6 request with tools goes through OpenAI’s Responses API and comes back as a normal chat completion. What it learns is kept per model for a day on each gateway replica, so later requests go out fitted without a refusal.',
          'Most requests never get that far. Each model has a capability record (Administration → Models → Edit → Capabilities): what its provider publishes, what Janus measured, and what an administrator set. Janus applies it before the request is sent: the reasoning level is fitted to the levels the model takes; a request for no reasoning (reasoning_effort none) is sent as the switch that model uses (for example enable_thinking: false on a self-hosted Qwen) once that switch has been measured to work or an administrator has set it; sampling settings the model refuses are left out; max_tokens is sent as max_completion_tokens where only that is taken; and tools go straight to the Responses API where that is the only place they work. /v1/models lists the accepted levels as janus.reasoning_efforts when they are known (an empty list: the model takes none).',
          'What a refusal teaches is remembered for later requests only where the record says nothing. Where the record speaks, a refusal fixes that one request and changes nothing shared, so one caller cannot change how a model is called for everyone; Janus measures the model again itself instead (at most once per model every six hours, and only while measuring is turned on under Administration → Models). If a record is wrong, set the value by hand: yours wins.',
          'Every change is shown on the response in the X-Janus-Reasoning-Adjusted header and on the request in the request log, for example “minimal->low temperature->omitted tools->responses”. An error Janus cannot fix is passed through unchanged.',
          'Anthropic: reasoning_effort is translated into the thinking form each Claude model takes. Claude 4.6 and later (all of Claude 5) get adaptive thinking with that effort and a summary of the thinking, which Janus returns as reasoning_content (minimal asks for the lowest effort, low; so does none, unless Anthropic lists the model as able to turn thinking off, in which case Janus sends thinking disabled), and the output cap is raised to 32,000 tokens when the caller set none. Earlier Claude models get a thinking budget (1,024 to 63,999 tokens by level, kept within the model’s output limit) and none leaves thinking off. Thinking needs the default temperature, so a temperature is left out when thinking is on. A request that sends Anthropic’s own thinking object is passed through as it is.',
          'Gemini: with thinking on, Gemini signs each tool call and refuses the next turn when the signature is missing, which most chat clients drop. Janus remembers each signature as it relays the tool call and puts it back when the call is replayed; a call it did not see (another replica, an older conversation) gets the placeholder Google documents for that case.',
        ],
      },
      {
        heading: 'The same model on more than one upstream',
        body: [
          'Two upstreams can serve a model under the same name — the same vLLM model on two nodes, or an old and a new endpoint while a pod moves. Each copy is its own catalog entry with its own rate card and grants, and the Models page marks it with a “+N upstream(s)” badge. A request for the name goes to the most recently discovered copy the caller is granted, so granting the new copy is enough to move traffic; the old copy’s grants never apply to the new one, and an ungranted copy is never used as a fallback.',
          'If only the address changed, edit the existing upstream’s base URL instead of adding a new one: the upstream keeps its models, rate cards and grants, and traffic follows the new address immediately.',
          'For one stable name users never have to change, create a managed model on the Managed models page, grant it, and repoint it whenever the model moves. Grants on a managed model are independent of the model it points at, so repointing moves every caller without touching a single grant.',
          'To use several copies at once, make the managed model a load-balanced pool (below).',
        ],
      },
      {
        heading: 'Load-balanced pools (Business)',
        body: [
          'A managed model can list several models — typically the same model served by several vLLM or llama.cpp servers — and Janus spreads its traffic across them. Open Managed models → Edit, and under Load balancing use Add a model. Callers keep using the one alias name; grants, quotas and the fallback stay on the alias, and the request log records which server actually answered.',
          'Balancing: Failover sends traffic to the servers with the lowest priority number and keeps higher numbers as standbys; servers that share a priority also share conversations. A server added under Failover gets the next number, so it starts as a standby; under the other policies it joins the serving tier. Round robin takes turns by weight. Least loaded picks the server with the shortest queue (waiting requests count double). Context aware compares how much of each server’s context capacity is taken by the conversations it is running, so one 100,000-token conversation counts for more than several short chats — set a server’s Context capacity to override what it reports. Whatever the policy, each server’s Priority (0–100) groups servers into tiers: lower numbers serve first and higher numbers only take traffic when every lower-priority server is out.',
          'Keep conversations together: every turn of a conversation goes to the server that already holds its prompt cache, which makes follow-up turns much faster. Janus recognizes a conversation from an X-Janus-Session, X-Session-Id or X-Conversation-Id header, the OpenAI prompt_cache_key field, or — when a client sends none — from its tools, system prompt and first message, which stay the same on every turn. Bounded (the default) moves a conversation to its second-choice server only while its own server is busier than the pool average by the chosen percentage and by a meaningful absolute amount; Strict moves it only when its server is out of service; Off balances every request separately.',
          'Every gateway replica makes the same choice for the same conversation without sharing any state on the request path, so pools work the same with one replica or many. Live load is read every 2 seconds from each server’s /metrics endpoint (vLLM: requests running and waiting, KV-cache use and size; llama.cpp: run llama-server with --metrics, and --slots for context figures). Servers without metrics (cloud APIs, Ollama) are balanced on Janus’s own in-flight counts and marked “No live metrics”. The full flag list per engine is in “Self-hosted engines”.',
          'Failures: a server that refuses a request before sending anything (connection error, 502, 503, 504, 429) is skipped and the request goes to the next server in the same call, so the caller does not see the error; nothing is retried once a response has started. Three consecutive failures (connection errors, 502, 503, 504 — not 429, which means the server is busy) take a server out for 5 seconds, doubling up to 2 minutes, and every replica takes it out together. Requests that were already running on the server when it was taken out belong to the same outage and do not lengthen it. A Google Vertex server whose sign-in at Google fails counts as a connection error. When every server is out, the alias’s fallback model serves (response header X-Janus-Fallback-Reason: pool_exhausted); without a fallback the request fails with a message naming the pool.',
          'A server that cannot take a request at all is passed over while another member can take it, and nothing counts against it: tools, pictures or a fixed answer format on AWS Bedrock, or a web search its provider does not run. When no member can, the request is refused with 400 and the reason; when one could but is down or busy, the caller gets that error instead and can try again. Each server is sent the request as the caller wrote it, fitted to that server’s own limits.',
          'When a member fails before answering, Janus retries on the next member only if that member gets the same Security Gateway checks, isn’t blocked by Child Safety for the caller, and the caller’s quota on it isn’t used up; a member that fails any of these is skipped. Bind a stricter policy to the pool’s name rather than to one member if every member should be checked the same way. Security Gateway classifiers are never pool members.',
          'When a server is taken out of rotation, administrators get one “Pool member taken out of rotation” alert per ejection.',
          'A non-streamed request that runs out of time waiting for its reply to begin is not counted against the server and is not tried on the next one: a non-streamed reply sends nothing until the whole answer is written, so the wait reflects how much was asked for, not the server\u2019s health. The caller gets the timeout; raise the time-to-first-byte limit or stream long answers. Servers that have really stopped answering are still found by health checks and by streamed requests.',
          'Pooled responses carry X-Janus-Pool-Member (model@upstream) and X-Janus-Pool-Reason (policy, affinity, spill, moved, retry or only). The editor’s Servers right now panel shows each server’s state, queue, context use and prompt-cache hit rate, refreshed every few seconds.',
          'Licensing: a pool of more than one model, or any policy other than Failover, needs a Business license with load balancing. When the license lapses, existing pools keep balancing and can still be shrunk, re-weighted or have servers switched off; adding or re-enabling servers and changing the policy are blocked.',
        ],
      },
      {
        heading: 'Verification',
        body: [
          'Administration → Settings → System status shows each upstream’s last check, latency, and last error. A user should now see the model in GET /v1/models within seconds.',
        ],
      },
      {
        heading: 'Rollback',
        body: [
          'Disabling an upstream stops all traffic through it and disables its models, while retaining every historical usage event that references it.',
          'Deleting an upstream first shows what depends on it: the models it hosts (all disabled by the delete), the managed models whose target lives there (they keep resolving by name but can no longer be served unless they have a fallback), and the direct grants on those models. While an enabled managed model still targets the upstream the delete is blocked — repoint or disable the alias on the Managed models page, or tick the explicit “delete anyway” acknowledgement (DELETE …?force=true) and repoint afterwards. An opt-in also removes the direct grants on the upstream’s models (?purge_grants=true) rather than leaving them attached to models nobody can call.',
        ],
      },
    ],
  },
  {
    slug: 'admin/self-hosted-engines',
    title: 'Self-hosted engines',
    summary:
      'Server flags that give Janus exact usage, real speed, the right context size and live load for vLLM, llama.cpp, Ollama and TEI, how to run self-hosted image, video and speech engines, and how to connect any other engine with a custom engine template.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Why engine settings matter',
        body: [
          'Janus works with any of these engines out of the box, but several figures are only as good as what the engine reports. Exact token counts and cost, the speed users see on the Models page, the context window on each model, prompt-cache savings and live load for pools all come from the engine. Without them Janus falls back to its own estimates, which are marked as such but are less accurate.',
          'Each engine section below lists what to turn on, what Janus reads, and what you lose without it. After changing flags, restart the server and run discovery again from Administration → Gateway → Upstreams so the context window is refreshed.',
        ],
      },
      {
        heading: 'vLLM',
        body: [
          'Provider type: vLLM. Base URL: the server root with /v1, for example http://vllm.example:8000/v1.',
          '`--enable-per-request-metrics` — returns each request’s timing (prefill time and decode time) with its usage. Janus records decode speed as reported by the provider; without it, speed is measured on the gateway’s clock and includes prompt processing, so long prompts make the model look slow. Requires engine statistics: do not also pass `--disable-log-stats`.',
          '`--enable-force-include-usage` — puts a usage block on every stream, even when a client does not ask for one. Janus already asks on the requests it forwards, so this is a safety net for exact metering.',
          '`--enable-prompt-tokens-details` — reports cached prompt tokens, so prompt-cache savings are billed at the cached rate and shown on the request log. Pair it with `--enable-prefix-caching`.',
          '`--max-model-len` — the context window Janus reads from /v1/models (max_model_len). Set it to what the server can actually hold; discovery copies it onto the model.',
          'Live load for pools: /metrics is on by default. Janus reads requests running and waiting, KV-cache use and prefix-cache hit rate from it every 2 seconds.',
          '`--served-model-name` — the model name users call. Keep it identical on every server of a pool so they appear as the same model.',
        ],
        code: {
          language: 'bash',
          code: 'vllm serve /models/qwen3-32b \\\n  --served-model-name qwen3-32b --max-model-len 32768 \\\n  --enable-prefix-caching --enable-prompt-tokens-details \\\n  --enable-force-include-usage --enable-per-request-metrics',
        },
      },
      {
        heading: 'llama.cpp (llama-server)',
        body: [
          'Provider type: llama.cpp server. Base URL: the server root with /v1, for example http://llama.example:8080/v1.',
          'Speed and token counts: llama-server returns its own timings (prompt and generation tokens per second) with every response. Janus records them as reported by the provider with no extra flag.',
          '`--metrics` — enables /metrics, which pools use for live queue length and KV-cache use. Without it the server is balanced on Janus’s own in-flight count, and the Servers right now panel marks its load “estimated”.',
          '`--slots` — enables /slots, which gives pools each server’s real context capacity and current use for context-aware balancing.',
          '`--ctx-size` and `--parallel` — the served context is ctx-size, which /v1/models reports as meta.n_ctx and Janus copies onto the model. With `--parallel N` and a non-unified KV cache (`--no-kv-unified`), each request gets ctx-size ÷ N, so set ctx-size to N × the context you want per request.',
          '`--alias` — the model name users call; without it the name is the GGUF file path. Keep it identical across a pool.',
          'Prompt caching is on by default (cache_prompt), and cached tokens are reported as prompt_tokens_details.cached_tokens.',
        ],
        code: {
          language: 'bash',
          code: 'llama-server -m /models/Qwen3-32B-Q4_K_M.gguf --alias qwen3-32b \\\n  --ctx-size 65536 --parallel 2 --no-kv-unified \\\n  --jinja --metrics --slots',
        },
      },
      {
        heading: 'Ollama',
        body: [
          'Provider type: Ollama. Base URL: the server root without /v1, for example http://ollama.example:11434. Discovery reads /api/tags and /api/show; traffic goes through Ollama’s OpenAI-compatible endpoint.',
          'Speed: the OpenAI-compatible endpoint returns no timings, so speed is measured on the gateway’s clock (marked Calculated by gateway in the request log). Treat it as a lower bound.',
          'Context window: discovery reads the model’s trained context length from /api/show, but Ollama serves only `num_ctx` (by default a few thousand tokens) unless told otherwise. Set `OLLAMA_CONTEXT_LENGTH` on the server, or a `PARAMETER num_ctx` in the Modelfile, and override the model’s context window in Administration → Gateway → Models to match. Otherwise long prompts are silently truncated by Ollama.',
          'Pools: Ollama has no /metrics endpoint, so pooled Ollama servers are balanced on Janus’s own in-flight counts. Set `OLLAMA_NUM_PARALLEL` to how many requests each server should run at once.',
          '`OLLAMA_KEEP_ALIVE` — keep models loaded (for example 24h). A model that has to load first makes the first request after idle very slow, which shows up in the speed and latency figures.',
        ],
      },
      {
        heading: 'Hugging Face TEI',
        body: [
          'Provider type: Hugging Face TEI. Base URL: the server root, for example http://tei.example:8080. TEI serves one embedding, reranker or classifier model per process; discovery reads /info and fills in the model name, its input cap (max_input_length) and, for a guard classifier, its security role.',
          '`--served-model-name` — the model name users call; without it Janus uses the last part of the model id.',
          'TEI has no chat endpoint: a TEI upstream only proxies /v1/embeddings. Use it for embeddings and for the Prompt Guard classifier (see Security gateway).',
        ],
      },
      {
        heading: 'Other OpenAI-compatible servers',
        body: [
          'SGLang, LM Studio, LocalAI, TGI’s OpenAI endpoint and similar servers work with the Other OpenAI-compatible endpoint provider type. Check three things on the first requests in the request log: the counting method should say Reported by upstream (not Estimated from byte count), streamed requests should carry token counts (the server must honor stream_options.include_usage), and the model’s context window should be filled in after discovery. Set any missing context window by hand in Administration → Gateway → Models.',
        ],
      },
      {
        heading: 'Image, video and speech engines',
        body: [
          'Self-hosted media servers that speak the OpenAI media endpoints work through the vLLM provider type (for vLLM and vLLM-Omni) or Other OpenAI-compatible (everything else). Base URL: the server root with /v1. Recommended engines: images — vLLM-Omni (`vllm serve Qwen/Qwen-Image --omni`, also Z-Image, FLUX), SGLang Diffusion, or LocalAI with the diffusers backend, for example http://omni-image.example:8000/v1; video — vLLM-Omni or SGLang Diffusion serving Wan 2.2, LTX-Video or HunyuanVideo on /v1/videos, for example http://omni-video.example:8000/v1; text to speech — Kokoro-FastAPI (http://kokoro.example:8880/v1), Speaches, vLLM-Omni with Qwen3-TTS, Chatterbox or Orpheus wrappers; speech to text — vLLM with Whisper or Qwen3-ASR, Speaches (faster-whisper), or whisper.cpp started with `--inference-path /v1/audio/transcriptions`.',
          'Discovery names the model type from /v1/models: SGLang’s task_type when it is listed, else the model name (Wan, LTX, HunyuanVideo, CogVideoX → video; Qwen-Image, Z-Image, FLUX, Stable Diffusion, HiDream → image; Kokoro, Chatterbox, Orpheus, XTTS, Piper, F5, Fish Speech → text to speech; Whisper, Parakeet, Canary, ASR → speech to text). If a name gives no hint, set the model’s output (image, video, or sound without text) under Capabilities on the model; discovery keeps what you set. Servers with no /v1/models (whisper.cpp) need the model name added by hand.',
          'Pricing uses the same price builder as every other model: per image, per second of video, per 1M characters for text to speech, per minute of audio for speech to text. Janus measures the unit itself — images returned, the seconds a video job asked for (or num_frames ÷ fps, or the seconds the engine’s job reports), characters sent, and minutes of audio from the reply (usage seconds or verbose_json duration) or a WAV upload. Until a price is set the request log shows Measured, unpriced: not free, just missing a price.',
          'Multipart requests (image edits, vLLM-Omni video jobs, audio uploads) are routed and metered by their form fields, and the Security gateway checks their prompt and other text fields; uploaded images and audio are never read as text. xAI takes image edits only as JSON, so an image-edit form sent to an xAI model (Grok Imagine; organization upstream at api.x.ai or a personal xAI plan) is sent on as xAI’s JSON body: the pictures as data URLs (image for one, images for up to five), prompt, model, n, response_format, and size as aspect_ratio where xAI has that ratio; fields xAI does not take (quality, background, mask) are left out. JSON edit requests pass through unchanged.',
          'Image links: LocalAI and other servers can answer with a link on their own address (often plain http on an internal name). Janus fetches such an image itself, through the upstream’s header policy, and returns it inline (b64_json, or a data: URL when the caller asked for response_format url). Links on any other host are passed through untouched.',
          'Pools: servers are checked at /health, then /readyz, /healthz, /health/ready, /v1/health/ready (NVIDIA NIM), /system_stats (ComfyUI) and finally /v1/models. A server that answers 503 while it loads a model is not sent traffic until it is ready.',
          'Licenses: several popular speech model weights are not licensed for commercial use — XTTS v2 (Coqui Public Model License), F5-TTS (CC BY-NC) and Fish Speech / OpenAudio (CC BY-NC-SA). Check the weights’ license before offering them in a company. Kokoro (Apache 2.0), Chatterbox (MIT), Whisper (MIT), Wan 2.2 (Apache 2.0) and Qwen-Image (Apache 2.0) carry no such restriction.',
          'Safety: open-weight image and video models have no provider-side content filter. Prompts are checked like any request. Generated images are checked by image safety (always for children); finished videos are checked by video safety when a video classifier is chosen; a child gets videos only from a request Child Safety checked first.',
        ],
        code: {
          language: 'bash',
          code: '# Qwen-Image on vLLM-Omni, then in Janus: provider type vLLM, base URL http://omni-image.example:8000/v1\nvllm serve Qwen/Qwen-Image --omni --port 8000\n\n# Kokoro text to speech, base URL http://kokoro.example:8880/v1 (Other OpenAI-compatible)\ndocker run -p 8880:8880 ghcr.io/remsky/kokoro-fastapi-cpu:latest',
        },
      },
      {
        heading: 'Speech engines for voice calls',
        body: [
          'Janus Chat can hold voice calls with a speech-to-text and a text-to-speech model on your own servers (Administration → Chat → Voice calls → Add a voice). These two were tested together, with the settings below.',
          'Speech to text: Voxtral Mini 4B Realtime on vLLM (Apache 2.0; about 8 GB of graphics memory with the settings below). It writes while people speak, over vLLM’s /v1/realtime WebSocket, and also takes recordings on /v1/audio/transcriptions. Add it with the provider type vLLM. Janus knows Voxtral Realtime by its name. Another speech-to-text model with “realtime” in its name is taken for a live voice model: serve it under a name with “transcribe” in it, or set its type. A proxy between Janus and the engine must pass WebSockets. With these settings Voxtral stops listening after about two minutes of one utterance; Janus begins a new one well before that. Any server with /v1/audio/transcriptions works with recordings, such as Whisper or Qwen3-ASR on vLLM, or Speaches.',
          'Text to speech: Kokoro (Apache 2.0) needs no graphics card; add Kokoro-FastAPI with the provider type Other OpenAI-compatible. Janus asks the engine for its list of voices at /v1/audio/voices; when it has none, type the voice’s name. Janus asks for WAV and falls back to raw PCM (which must be 24 kHz, 16-bit, mono) and MP3, whatever the engine can make.',
          'Plan for how many people talk at once. A small card writes down two people at a time; a third waits a moment. Keep the engines loaded: the first request after a start takes several seconds. The engines have no accounts of their own, so let only Janus reach them.',
        ],
        code: {
          language: 'bash',
          code: '# Speech to text, base URL http://voxtral.example:8000/v1, provider type vLLM\nvllm serve mistralai/Voxtral-Mini-4B-Realtime-2602 --port 8000 \\\n  --served-model-name voxtral-mini-4b-transcribe \\\n  --tokenizer-mode mistral --config-format mistral --load-format mistral \\\n  --quantization fp8 --max-model-len 1500 --max-num-seqs 2 \\\n  --gpu-memory-utilization 0.45 --kv-cache-memory-bytes 2200M\n\n# Text to speech on the CPU, base URL http://kokoro.example:8880/v1\ndocker run -p 8880:8880 ghcr.io/remsky/kokoro-fastapi-cpu:v0.11.0\n\n# Check both\ncurl http://voxtral.example:8000/v1/audio/transcriptions -F model=voxtral-mini-4b-transcribe -F file=@question.wav\ncurl http://kokoro.example:8880/v1/audio/speech -H "Content-Type: application/json" -d \'{"model":"kokoro","voice":"af_heart","input":"Hello from Janus."}\' -o hello.mp3',
        },
      },
      {
        heading: 'Video jobs and generated files',
        body: [
          'A video model on a self-hosted OpenAI-compatible engine (vLLM-Omni, SGLang Diffusion, LocalAI) runs as a Janus video job. POST /v1/videos goes through every usual check, then Janus answers with its own id (video_janus_…). GET /v1/videos/{id}, GET /v1/videos/{id}/content and DELETE /v1/videos/{id} are answered by Janus, only for the person or service token that made the video. The engine’s own id and any internal address never reach the caller. The OpenAI videos API takes a new video as a form, and vLLM-Omni reads only form fields, so a JSON POST /v1/videos is sent on to the engine as a form with the same fields (text as text, numbers as sent, nested values as JSON text, null left out). Cloud providers and requests that are already forms are sent unchanged.',
          'Janus follows each job up in the background, also after a restart. When the video is finished, Janus keeps it in file storage, removes the engine’s copy and bills the job then, at the model’s per-second price from the price builder. The length is what the engine reports it made: duration_s, else num_frames ÷ fps, else seconds (vLLM-Omni leaves seconds at the length asked for, so it is read last); the length asked for applies only when the engine reports none. Failed, cancelled and lost jobs are not billed. A finished video that cannot be downloaded within a day of the request ends as failed (download_failed); one over a custom template’s response limit ends at once (result_too_large). The model needs the video type (discovery sets it from the name; you can set it in Models). Cloud providers (OpenAI, xAI, Google) keep their own job handling.',
          'Images: ask for response_format=url and Janus keeps each image and answers with a Janus link; b64_json (the default) stays inline. Links look like /v1/media/{id}?expires=…&sig=… and work without a key until they expire (60 minutes by default). The owner can always fetch /v1/media/{id} with their API key.',
          'Retention and limits (Administration → Settings → General → Generated media): files are kept 90 days and up to 2 GB per person or service token by default. A new file that would go over the limit removes that owner’s oldest files first; making media is never refused for lack of room. Files larger than the file storage’s per-file limit (JANUS_STORAGE_MAX_OBJECT_BYTES, 25 MB by default) are not kept: such videos are relayed from the engine instead, so raise the limit if you expect long videos. People see and delete their files in Settings → Files.',
        ],
      },
      {
        heading: 'ComfyUI',
        body: [
          'Provider type: ComfyUI (workflow templates). Base URL: the server root, for example http://comfyui.comfyui.svc:8188. ComfyUI has no OpenAI API and no fixed model list, so Janus serves workflow templates that an administrator makes: open the upstream, choose Workflows, and add a template. Each template is one model (image, video or audio) with grants, pricing, routing, rules, quotas and safety checks like any other. Callers never send workflows of their own.',
          'Making a template: in ComfyUI build and test the workflow, then use Workflow → Export (API) and paste that JSON. Suggest mapping fills in which node inputs the request fields set: the prompt and negative prompt (the text inputs the sampler is wired to), width, height and batch (the empty latent), seed, steps and cfg (the sampler), frames and fps (video), and the input image (LoadImage, for /v1/images/edits). Name the output node (SaveImage, SaveVideo, VHS_VideoCombine or SaveAudio). Defaults apply when a request leaves a field out; limits (largest size, steps, batch, frames, seconds) refuse bigger requests with a clear error. Two examples (SDXL text-to-image, Wan 2.2 5B text-to-video) can be added with one click; check their model file names against your models folder first.',
          'Checks on save: the JSON must be the API format; every mapped input must exist and must not be wired to another node; every node class must exist on the engine (read from /object_info when it is reachable). Nodes that read or write arbitrary files, fetch URLs or run code (for example WAS Load Text File and Image Save, VHS path loaders, AnyNode, Evaluate Integers, anything named like Python or exec) are refused unless Allow unsafe nodes is on; that override is audited.',
          'Requests: /v1/images/generations and /v1/images/edits (multipart, the image is uploaded to ComfyUI’s input folder) wait for the result and answer with b64_json, or with Janus links when response_format=url. Image safety applies to these answers like to any engine’s. /v1/videos answers at once with a Janus video job, billed per second when it finishes (the length is frames ÷ fps of the filled template). /v1/audio/speech runs an audio template (input is the prompt) and answers with the audio file, billed per character. Fields Janus reads: prompt, negative_prompt, size or width and height, n, seed, steps (num_inference_steps), guidance_scale, strength, seconds, num_frames, fps.',
          'Time and load: an image waits up to the workflow’s timeout_seconds (else the gateway’s media timeout); when it runs out Janus stops the prompt on the engine (/queue delete and /interrupt) and answers 504. With max_queue set, new work is refused with 503 and Retry-After while the engine already has that many prompts running or waiting. DELETE /v1/videos/{id} stops a running video the same way.',
          'Security: ComfyUI has no sign-in, and anyone who can reach it can run any workflow and read every output file. Allow only Janus to reach it (a Kubernetes NetworkPolicy that admits only the Janus pods on port 8188), or put an authenticating proxy in front and enter its key as the upstream key; Janus sends it as a bearer token. A header policy on the upstream works too.',
          'Disk: after reading the result Janus removes the prompt from ComfyUI’s history, but ComfyUI has no way to delete output or uploaded input files over its API. Janus writes them under output/janus and input/janus; remove old ones with a cron job or sidecar, for example find /comfyui/output/janus /comfyui/input/janus -type f -mmin +120 -delete.',
          'Health: discovery reads /system_stats (the upstream turns unhealthy when it fails); the Workflows tab shows the version, GPUs and queue. Progress of a running video is not reported (ComfyUI only sends it over its websocket), so its status is queued, in progress, then completed.',
        ],
      },
      {
        heading: 'Custom engines',
        body: [
          'Provider type: Custom engine. Use it for an inference server that does not speak the OpenAI API: an in-house image service, a research model behind a small web server, a hosted endpoint with its own request format. Janus calls the engine over HTTP using a template you build for each model. Callers, apps and Janus Chat keep using the normal Janus API (/v1/images/generations, /v1/images/edits, /v1/videos, /v1/audio/speech, /v1/audio/transcriptions, /v1/embeddings, /v1/rerank); Janus translates each call into the engine’s request and turns the engine’s answer back into the standard answer. Grants, pricing, quotas, safety checks and the request log work as for any other model.',
          'What to get from the engine’s operator first: the base URL; how to sign in (a key, or the headers it expects); for each kind of work, one curl command that works and an example of what the engine answered; and, for engines that start a job and finish later, the call that checks a job’s state with an example answer.',
          '1. Administration → Gateway → Upstreams → Add upstream, provider type Custom engine. Enter the base URL and the key. If the engine needs other sign-in headers (for example Cloudflare Access), add them with a header policy for this upstream. Save.',
          '2. Open the upstream, choose the Models tab, then Add model. Enter the Engine model name (the name the engine knows the model by; callers use it too), and optionally a display name and description. Under What the model takes and makes, tick Goes in and Comes out: Text in and Image out gives an Image section, Image in as well adds Image edit, Video out gives a Video section. Text in and Audio out gives Speech, Audio in and Text out gives Transcription, Text in and Embedding out gives Embeddings, Documents in with Score out gives Reranking, and Text in with Text out gives Chat (tick Image in as well when the model reads images). Start from can fill in a starting template for well-known server types.',
          '3. Build each section. Request: the method and the Path, which is added to the upstream address (for example /api/generate). Body: the JSON the engine expects. Drag parameters from the Parameters list into the body, or tap one to insert it at the cursor; * marks the required ones, which must be placed before saving. Fill from a curl command fills the method, path and body from the operator’s command, turns recognized values into parameters and leaves secrets out.',
          '4. Answer: choose Works in one step when the engine answers with the result, or Starts a job when it answers with a job id. Paste an example answer, choose what Tapping a value fills (where the result is, where the job id is, where the job state is) and tap the value in the example. Set The result is to the file itself, Base64 text, a link or a data URL. Speech, transcription, embeddings and reranking always work in one step: a transcript is Text (leave Where the text is empty when the whole answer is the text), embeddings are A list of vectors, and reranking is A list of scores, with Where each index is and Where each score is read inside each item.',
          '5. Limits and parameter settings: set the largest values the engine accepts (images per request, frames, a size multiple, characters per text, a timeout). For embeddings, tick One text per call when the engine takes one text at a time; Janus then makes one call per text. For each parameter you can set a default and a range, and choose what happens when a caller sends it but the template has no place for it: Ignore it, or Refuse the request.',
          '6. Test: Run test sends one small request with the template as it stands, saved or not, and shows the request sent, the engine’s answer and what Janus would return. Speech takes a text to speak, Embeddings one text per line, Reranking a query and documents one per line, Transcription an audio file you upload (or a one-second test tone), and Chat a message (the report shows the reply, the finish reason, the token counts and, when the template streams, the streamed reply with its first events). Tests are never billed. Then Save model.',
          '7. A saved model waits for approval. On Administration → Gateway → Models, set its price (per image, per second of video or audio, per character of speech, or per token of chat, embeddings and reranking), grant it to people or teams, and enable it. Under Usage you can point at the count the engine reports; otherwise Janus counts it.',
          'What works today: every kind of work the builder offers: chat, image, image edit, video, speech, transcription, embeddings and reranking. Examples for the newer kinds of work follow below.',
          'Editing a model’s template raises its version. Video jobs already running finish with the version they started on. Leaving the builder or closing the upstream panel with unsaved changes asks first.',
        ],
        code: {
          language: 'json',
          code: '{\n  "modalities": { "in": ["text"], "out": ["image"] },\n  "operations": {\n    "image": {\n      "request": {\n        "method": "POST",\n        "path": "/api/generate",\n        "content_type": "json",\n        "body": { "text": "{{prompt}}", "w": "{{width}}", "h": "{{height}}", "count": "{{n}}" }\n      },\n      "response": {\n        "mode": "sync",\n        "result": { "type": "base64", "path": "$.pictures[0].png" },\n        "result_many": "$.pictures[*].png"\n      },\n      "params": { "prompt": { "required": true }, "seed": { "unmapped": "ignore" } },\n      "limits": { "max_n": 4, "size_multiple": 16 }\n    }\n  }\n}',
        },
      },
      {
        heading: 'Custom engine jobs',
        body: [
          'An engine that answers with a ticket and finishes later is set up with Starts a job. Janus sends the request, reads the job id from the answer, then makes the Status check call (write {{job_id}} where the id goes in the path) every few seconds until the state is one of the Finished values or one of the Failed values. A video becomes a normal Janus video job: the caller gets a Janus id, and the result is kept and billed when it finishes. Failed and cancelled jobs are not billed. An optional cancel call stops the job on the engine when the caller deletes it; an optional fetch call gets the result with a separate request.',
          'The example below is an engine that takes POST /api/video/submit and answers {"ticket": "…"}; GET /api/video/ticket/{id} answers {"state": "running", "pct": 40} and, when done, {"state": "done", "files": {"mp4": "/files/…mp4"}}.',
        ],
        code: {
          language: 'json',
          code: '{\n  "modalities": { "in": ["text"], "out": ["video"] },\n  "operations": {\n    "video": {\n      "request": {\n        "method": "POST",\n        "path": "/api/video/submit",\n        "content_type": "json",\n        "body": { "prompt": "{{prompt}}", "seconds": "{{seconds}}" }\n      },\n      "response": {\n        "mode": "job",\n        "job": {\n          "id": "$.ticket",\n          "poll": { "method": "GET", "path": "/api/video/ticket/{{job_id}}" },\n          "status": "$.state",\n          "done": ["done"],\n          "failed": ["failed"],\n          "progress": "$.pct",\n          "result": { "type": "url", "path": "$.files.mp4" },\n          "poll_seconds": 5\n        }\n      },\n      "params": { "prompt": { "required": true } },\n      "limits": { "timeout_seconds": 900 }\n    }\n  }\n}',
        },
      },
      {
        heading: 'Custom engine speech',
        body: [
          'An engine that takes POST /api/tts with {"text": "…"} and answers with the audio file itself. Janus returns it as the answer to /v1/audio/speech.',
        ],
        code: {
          language: 'json',
          code: '{\n  "modalities": {\n    "in": [\n      "text"\n    ],\n    "out": [\n      "audio"\n    ]\n  },\n  "operations": {\n    "speech": {\n      "request": {\n        "method": "POST",\n        "path": "/api/tts",\n        "content_type": "json",\n        "body": {\n          "text": "{{input}}",\n          "voice": "{{voice}}"\n        }\n      },\n      "response": {\n        "mode": "sync",\n        "result": {\n          "type": "raw"\n        }\n      },\n      "params": {\n        "input": {\n          "required": true\n        }\n      },\n      "limits": {\n        "max_input_chars": 4096\n      }\n    }\n  }\n}',
        },
      },
      {
        heading: 'Custom engine transcription',
        body: [
          'An engine that takes POST /api/stt with the audio as a form upload in the field audio and answers {"result": {"transcript": "…"}}. Janus returns the transcript from /v1/audio/transcriptions.',
        ],
        code: {
          language: 'json',
          code: '{\n  "modalities": {\n    "in": [\n      "audio"\n    ],\n    "out": [\n      "text"\n    ]\n  },\n  "operations": {\n    "transcribe": {\n      "request": {\n        "method": "POST",\n        "path": "/api/stt",\n        "content_type": "multipart",\n        "body": {\n          "language": "{{language}}"\n        },\n        "files": {\n          "file": {\n            "field": "audio",\n            "as": "part"\n          }\n        }\n      },\n      "response": {\n        "mode": "sync",\n        "result": {\n          "type": "text",\n          "path": "$.result.transcript"\n        }\n      },\n      "limits": {\n        "timeout_seconds": 300\n      }\n    }\n  }\n}',
        },
      },
      {
        heading: 'Custom engine embeddings',
        body: [
          'An engine that takes POST /api/embed with {"texts": ["…"]} and answers {"vectors": [[…], […]]}. {{input|list}} is the caller’s texts, always as a list (most OpenAI clients send one string; without |list the engine would get a bare string); Janus returns the vectors from /v1/embeddings in the same order.',
        ],
        code: {
          language: 'json',
          code: '{\n  "modalities": {\n    "in": [\n      "text"\n    ],\n    "out": [\n      "embedding"\n    ]\n  },\n  "operations": {\n    "embed": {\n      "request": {\n        "method": "POST",\n        "path": "/api/embed",\n        "content_type": "json",\n        "body": {\n          "texts": "{{input|list}}"\n        }\n      },\n      "response": {\n        "mode": "sync",\n        "result": {\n          "type": "vectors",\n          "path": "$.vectors"\n        }\n      },\n      "limits": {\n        "max_input_chars": 8000\n      }\n    }\n  }\n}',
        },
      },
      {
        heading: 'Custom engine reranking',
        body: [
          'An engine that takes POST /api/rank with {"q": "…", "docs": ["…"]} and answers {"ranking": [{"doc": 2, "s": 0.91}, …]}. Where each index is ($.doc) and Where each score is ($.s) are read inside each item; Janus returns the results from /v1/rerank, best first.',
        ],
        code: {
          language: 'json',
          code: '{\n  "modalities": {\n    "in": [\n      "text",\n      "documents"\n    ],\n    "out": [\n      "score"\n    ]\n  },\n  "operations": {\n    "rerank": {\n      "request": {\n        "method": "POST",\n        "path": "/api/rank",\n        "content_type": "json",\n        "body": {\n          "q": "{{query}}",\n          "docs": "{{documents}}"\n        }\n      },\n      "response": {\n        "mode": "sync",\n        "result": {\n          "type": "scores",\n          "path": "$.ranking",\n          "index": "$.doc",\n          "score": "$.s"\n        }\n      },\n      "limits": {}\n    }\n  }\n}',
        },
      },
      {
        heading: 'Custom engine chat',
        body: [
          'Text in and Text out gives a Chat section. Callers and Janus Chat use the normal /v1/chat/completions; Janus writes the conversation into the engine’s request and turns the reply back into a standard chat answer. Place one of two parameters: {{messages}} is the conversation as a list of role and content pairs, and {{prompt_text}} is the conversation written out as one text. With {{prompt_text}}, Conversation format chooses Plain text or ChatML. {{system}}, {{max_tokens}}, {{temperature}}, {{top_p}}, {{stop}}, {{seed}} and {{model}} are optional.',
          'Answer: Where the reply is points at the text (leave it empty when the whole answer is the text). Where the finish reason is and What the engine’s finish values mean turn the engine’s own words into Stop, Too long or Blocked. Under Usage, point at the prompt and reply token counts. When the engine reports none, Janus estimates them from the size of the request and the reply, and the request log shows them as estimated.',
          'How replies stream: under Streaming, choose Server-sent events or One JSON object per line, then say Where each new piece of text is. Path when streaming and Extra body fields when streaming change the request for streamed calls only (for example {"stream": true}). Janus knows the stream ended from the End marker text (for example [DONE]) or Where the last-event flag is; the finish reason and token counts can be read from the events too. Tick The engine only streams when it cannot answer all at once: Janus then collects the stream into one reply for callers that did not ask for a stream. With None, a caller that asks for a stream gets the whole reply in one piece. Paste an example answer accepts one event line (data: … included) to fill the streaming paths.',
          'Tool calling is not supported: Janus Chat does not offer tools for these models, and Janus does not measure them with capability probes, because the template already says what they do. Images in messages reach the engine only when Goes in has Image (place {{images}} or use {{messages}}); otherwise images are refused.',
          'The example is an engine that takes POST /api/complete with {"prompt": "…", "max_new": 200} and answers {"output": {"text": "…", "stop": "eos"}, "counts": {"in": 9, "out": 3}}. With "stream": true it sends one JSON object per line, {"piece": "Hel"}, and ends with {"done": true, "stop": "max_len", "counts": {…}}.',
        ],
        code: {
          language: 'json',
          code: '{\n  "modalities": {\n    "in": [\n      "text"\n    ],\n    "out": [\n      "text"\n    ]\n  },\n  "operations": {\n    "chat": {\n      "request": {\n        "method": "POST",\n        "path": "/api/complete",\n        "content_type": "json",\n        "body": {\n          "prompt": "{{prompt_text}}",\n          "max_new": "{{max_tokens}}"\n        }\n      },\n      "response": {\n        "mode": "sync",\n        "result": {\n          "type": "text",\n          "path": "$.output.text"\n        },\n        "finish": "$.output.stop",\n        "finish_map": {\n          "eos": "stop",\n          "max_len": "length"\n        }\n      },\n      "usage": {\n        "prompt_tokens": "$.counts.in",\n        "completion_tokens": "$.counts.out"\n      },\n      "stream": {\n        "format": "ndjson",\n        "body": {\n          "stream": true\n        },\n        "delta": "$.piece",\n        "done_path": "$.done",\n        "finish": "$.stop",\n        "usage": {\n          "prompt_tokens": "$.counts.in",\n          "completion_tokens": "$.counts.out"\n        }\n      },\n      "limits": {\n        "timeout_seconds": 120\n      }\n    }\n  }\n}',
        },
      },
      {
        heading: 'Custom engine chat over server-sent events',
        body: [
          'The same engine with a separate streaming address: POST /api/complete_sse sends server-sent events, data: {"token": {"text": "Hel"}}, and a last event that carries {"details": {"finish": "eos"}}. Path when streaming is /api/complete_sse, Where each new piece of text is is $.token.text and the finish reason is at $.details.finish. This engine sends no end marker: the stream ends when the engine closes it after the finish reason.',
        ],
        code: {
          language: 'json',
          code: '{\n  "modalities": {\n    "in": [\n      "text"\n    ],\n    "out": [\n      "text"\n    ]\n  },\n  "operations": {\n    "chat": {\n      "request": {\n        "method": "POST",\n        "path": "/api/complete",\n        "content_type": "json",\n        "body": {\n          "prompt": "{{prompt_text}}",\n          "max_new": "{{max_tokens}}"\n        }\n      },\n      "response": {\n        "mode": "sync",\n        "result": {\n          "type": "text",\n          "path": "$.output.text"\n        },\n        "finish": "$.output.stop",\n        "finish_map": {\n          "eos": "stop",\n          "max_len": "length"\n        }\n      },\n      "usage": {\n        "prompt_tokens": "$.counts.in",\n        "completion_tokens": "$.counts.out"\n      },\n      "stream": {\n        "format": "sse",\n        "path": "/api/complete_sse",\n        "delta": "$.token.text",\n        "finish": "$.details.finish"\n      },\n      "limits": {}\n    }\n  }\n}',
        },
      },
      {
        heading: 'Custom engine security',
        body: [
          'No code runs: a template only places values and reads fields from the answer, with a fixed set of conversions.',
          'Secrets live only on the upstream, in its key and header policy. Templates hold no keys or tokens; the builder warns when a header looks like a secret, and the Test report shows header names, not values.',
          'Janus sends requests only to the upstream’s host. Paths are relative to the upstream address, and redirects to another host are refused. Result links on another host are fetched only when that host is listed in the template’s fetch_hosts (JSON view).',
          'Engine answers are treated as untrusted: their size is capped, their type is checked, and generated images and videos go through the same safety checks as any other engine’s.',
        ],
      },
      {
        heading: 'Checking an engine is set up well',
        body: [
          'Open the request log, filter by the model, and open a recent request. Counting method should be Reported by upstream. Throughput should say Measured by upstream for vLLM (with per-request metrics) and llama.cpp; Calculated by gateway means Janus timed it. Cached input tokens should appear on repeat prompts if prefix caching is on.',
          'For pools, Managed models → Edit → Servers right now should mark each vLLM or llama.cpp server’s load “live” and show its queue and context use; “estimated” means its metrics are not being read.',
        ],
      },
    ],
  },
  {
    slug: 'admin/quotas',
    title: 'Setting quotas',
    summary: 'Choose a metric, a window, and a breach behavior.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'What a quota measures',
        body: [
          'Administration → People & Usage → Quotas. Each quota caps input tokens, output tokens, spend (USD), requests, or one kind of media (see Media quotas below) over a calendar day, week or month, or a rolling 24 hours, 7 days or 30 days. It applies to a person or a team, and covers all models or one model, managed model or router; a managed model or router counts everything sent to it, whichever model served.',
          'Warning alerts go out at 80% and 95% of the limit unless you set your own percentages (up to 10); a breach alert always fires at 100%.',
          'A window that needs more usage history than Janus keeps (JANUS_USAGE_RETENTION_DAYS, 365 days by default) is refused, because it would undercount. Team quotas need that history even for calendar windows; a calendar quota on a person or service token keeps its own count, so the cleanup of old usage does not reset it.',
          'Service tokens can be capped too, from the Quotas page or with subject_type service_token in POST /api/v1/admin/quotas.',
          'Rate limits (Quotas → Rate limits → New rate limit) cap requests per minute on an endpoint. Applies to: people (everyone or one person) or a service token; a service-token rule throttles only that integration. When several rules apply to a request, all of them must allow it, and a request that one of them refuses does not count toward the others. Rate limits are enforced while the per-endpoint rate limits feature flag is on.',
          'A Janus Chat reply counts as one request toward rate limits and request-count quotas, however many calls it makes (tool rounds, deep research, media, title). Tokens and cost count for every call. With Compare, each model’s answer counts as one request.',
          'A request Janus refuses (a quota, a policy, a wrong model name) is listed in the request log but does not use a request quota. A request the provider failed does.',
        ],
      },
      {
        heading: 'Media quotas: pictures, video and sound',
        body: [
          'Spend and token quotas cannot hold back media on their own: a self-hosted picture or video model priced at $0 never fills a spend quota. Under Metric, the Pictures, Video, Sound and Transcription groups add limits by count (Images made, Videos made, Sound clips made), by time (Video minutes, Sound minutes, Transcription minutes — entered in minutes, halves allowed) and by spend for that kind of media (from the billed price, so a $0 model never fills it). They combine with every other quota and use the same windows, people, teams and service tokens.',
          'Sound covers text to speech (/v1/audio/speech, ComfyUI audio workflows) and music. Sound clips made counts what somebody asks for as a clip: a request of an app to /v1/audio/speech, or a song. Read aloud in Chat, the spoken sentences of a voice call and voice samples are made in many small parts, so they count by Sound minutes and by the price of the speech model, and use up no clips. Speech to text is counted separately as Transcription minutes, so a limit on making sound never stops dictation or the transcripts Chat makes of attached files.',
          'Before the request reaches the model, Janus sets aside what it plans to make: the number of images asked for (n), the video length asked for (8 seconds when it does not say), read-aloud length from the text (about 15 characters a second), 30 seconds for a music clip, and for transcription the length of a WAV upload or an estimate from the file size. A request that would go over is refused with policy.quota_exceeded (HTTP 429, in the caller’s API format, Gemini included), saying what it asked for and what is left. Two requests can never both take the last unit: the check and the set-aside happen together. Once the request is recorded, the set-aside is replaced by what was actually made.',
          'A video Janus runs as a job keeps its set-aside until the job ends: when it completes, the real length counts; when it fails or is cancelled, nothing counts and the set-aside is given back. Videos run by a provider (xAI, OpenAI, Google) count when started, and their spend when the provider reports it.',
          'Chat’s Create images, Edit pictures, Create videos and Create music tools go through the same quotas. When a limit stops one, the chat model is told the limit in plain words and passes it on, and the line above the message box says which media is used up; messages keep working.',
          'Media quotas count media made after the update that added them; media made earlier is not counted.',
        ],
      },
      {
        heading: 'Set limits with headroom',
        body: [
          'The default breach behavior lets an in-flight request finish, so a single large streaming completion can overshoot the limit. Choose a limit that tolerates one maximum-size request beyond it.',
          '“Cut the stream immediately” stops a stream as soon as the limit is reached, counting the stream’s own tokens, so the overshoot is at most the last chunk — but it cuts users off mid-answer. Reach for it only when a hard ceiling matters more than the experience.',
        ],
      },
      {
        heading: 'Team quotas',
        body: [
          'A team quota measures every member’s usage together. Combined with a per-user quota it produces a shared budget with an individual cap inside it.',
        ],
      },
      {
        heading: 'Delegating to team leads',
        body: [
          'Each team’s page in Administration → People & Usage → People → Teams has a “Team leads may edit quotas” checkbox under Administrator controls. When an administrator ticks it, that team’s lead gets a quota-management panel on their team page and can add, edit (limit and whether to cut streams) and remove quotas for that team only — never for other teams, individuals, or global settings. Leads cannot create quotas while license creation is paused, and cannot create or change quotas of a deleted team.',
          'Every change a lead makes is audit-logged with their identity, exactly like an admin edit. Untick the checkbox to withdraw the delegation at any time; existing quotas keep enforcing either way.',
        ],
      },
    ],
  },
  {
    slug: 'admin/pricing',
    title: 'Pricing by modality',
    summary:
      'Token rates are per million tokens and price lines cover the other units — here is how each kind of model actually bills, and what to type in.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'One rate card, many billing models',
        body: [
          'Janus prices token usage from the model’s token rates in USD per million tokens, using the token counts the upstream reports. That is the native unit for chat and embeddings. Providers quote speech, transcription, image and video models in their own units — per minute, per character, per image, per second — and Janus measures characters, images and video seconds itself and prices them with the model’s price lines in that unit. When the provider quotes the cost of the call, that quote is the cost. The tables below show each modality in the shape its provider publishes, with the figure to enter in Janus highlighted.',
          'Figures are illustrative public list prices at the time of writing; check the provider’s pricing page before relying on attribution. A rate card with the wrong denominator is the most common cause of a bill that does not reconcile.',
        ],
      },
      {
        heading: 'Audio, image and video tokens, service tiers and billing conditions',
        body: [
          'Janus reads how the provider says a call was billed and prices each part. Per-modality token counts: OpenAI prompt_tokens_details and completion_tokens_details (audio_tokens, image_tokens, cached audio), the Responses, Images and transcription *_tokens_details, Gemini usageMetadata promptTokensDetails, candidatesTokensDetails and cacheTokensDetails (AUDIO, IMAGE, VIDEO), whole and streamed. Each part bills at the model’s rate for that modality (rate_in_audio_nanousd, rate_out_audio_nanousd, rate_in_image_nanousd, rate_cached_audio_nanousd …) and falls back to the plain rate when the model has none; reasoning and text stay at the text rates.',
          'Service tier from the response: OpenAI and other OpenAI-shaped providers’ service_tier (flex, priority, scale), Anthropic usage.service_tier (priority, batch) and fast mode (usage.speed fast, billed as tier fast), Bedrock serviceTier. The ordinary tier (default, standard, auto, on_demand) sets nothing. Anthropic usage.inference_geo us sets geo us (global sets nothing). Lines that name the tier or region apply (rate_in_nanousd@tier=flex); a model without them bills its plain rates.',
          'Billing conditions you set: when an account is billed differently and its responses cannot say so — a Spot endpoint, a Private Inference account, a US-only region — set Billing conditions on the upstream (Administration → Gateway → Upstreams → Edit: Service tier, Region) or on one model (Models → Edit → Billing conditions, which overrides the upstream’s per condition). The model’s prices for that tier or region then apply to every request, for example the catalog’s ×1.4 private-inference modifier for tier private. A tier the response reports wins over a set one. API: billing_conditions on PUT /api/v1/admin/upstreams/{id} and PATCH /api/v1/admin/models/{id} ({"tier":"private","geo":"us"}).',
          'Searches: hosted web searches the response counts (Gemini grounding queries, Anthropic server_tool_use.web_search_requests, OpenAI web_search_call items, Perplexity num_search_queries) are billed at the model’s price_ksearch_nanousd line when it has one, else at the provider’s published per-search fee where Janus knows it (Anthropic, Gemini); otherwise they are recorded and shown as not priced. A provider that quotes the call’s cost already includes them.',
          'The request log shows what was billed beyond plain text: under Billed as, each part with its tokens, rate and price line (“Audio input 1,200 tokens × $3.00 per million · rate_in_audio_nanousd”); under Billing conditions, each condition and whether the provider reported it or the upstream or model set it; and Searches with their cost.',
        ],
      },
      {
        heading: 'Chat and embeddings',
        body: [
          'Text models are the straightforward case: the provider bills the same units the rate card uses. Enter input, output and cached-input rates as published; leave cache-write rates empty unless the provider bills them (Anthropic does).',
        ],
        pricing: {
          variant: 'tokens',
          caption: 'Text models',
          unit: 'USD per 1M tokens',
          columns: ['Model', 'Input', 'Cached input', 'Output'],
          rows: [
            { cells: ['gpt-4o', '2.50', '1.25', '10.00'] },
            { cells: ['gpt-4o-mini', '0.15', '0.075', '0.60'] },
            { cells: ['claude-sonnet-4', '3.00', '0.30', '15.00'] },
            { cells: ['text-embedding-3-small', '0.02', '—', '—'] },
          ],
        },
      },
      {
        heading: 'Voice (text-to-speech)',
        body: [
          'Speech models are quoted two ways. Token-native models (gpt-4o-mini-tts) bill text input and audio output per million tokens, which the provider also expresses as an approximate per-minute cost. Janus can meter them only when the caller streams with stream_format: sse, whose final event reports the tokens; a plain audio response carries no usage.',
          'Character-billed models (tts-1, tts-1-hd) report no usage. Janus counts the characters of the text sent and bills them with the model’s per-million-characters price line (price_mchar_nanousd). Without that line the request is recorded as measured with no price set (measured_unpriced) at zero cost, and the System page lists the model.',
          'OpenAI retires tts-1, tts-1-hd and gpt-4o-mini-tts on January 6, 2027. After that date requests for them fail. Gemini text-to-speech models take the same /v1/audio/speech request, so a client can switch by changing only the model name; choose a 3.8 model for a client that expects mp3. To move clients without changing them, disable the OpenAI model, create a managed model with the same name (for example gpt-4o-mini-tts), point it at a Gemini speech model and grant it.',
          'Gemini speech (gemini-3.8-flash-tts, gemini-3.8-flash-lite-tts, gemini-3.1-flash-tts-preview, gemini-2.5-flash-preview-tts, gemini-2.5-pro-preview-tts) needs a Google Gemini upstream. Janus translates the OpenAI request to Google’s own API and returns the audio itself. Google reports text tokens in and audio tokens out for every request, streamed or not, and Janus bills those counts at the model’s rates.',
          'Formats: the 3.8 models return mp3, wav and pcm, and mp3 is the default when response_format is left out, as with OpenAI. The 3.1 and 2.5 models return wav (the default) and pcm, so check that a client which leaves response_format out can play wav. A format the model cannot return, such as opus, aac or flac, gets a 400 error that names the ones it can.',
          'The mp3 is Google’s own (44.1 kHz, mono, 128 kbit/s), passed on unchanged; pcm is 24 kHz, 16-bit, mono, with no header. Google’s speech guide does not list mp3 yet: if Google ever refuses it, set response_format to wav. The models have no speed setting: leave speed out or set it to 1.',
          'Streaming: stream_format sse sends OpenAI’s speech.audio.delta events as the audio is made, then speech.audio.done with the token counts, in every format the model returns. If Google ends the stream early, the last event is an error and the request log shows upstream.stream_interrupted. Without stream_format, Janus sends the audio once it is complete.',
          'instructions sets how the text is spoken on the 3.8 models and is never read aloud. The 3.1 and 2.5 models have no such setting, so Janus leaves instructions out for them. The text in input is spoken as written.',
          'Voices: OpenAI’s voice names work and always give the same Gemini voice: alloy → Kore, ash → Achird, ballad → Algieba, cedar → Schedar, coral → Sulafat, echo → Iapetus, fable → Puck, marin → Despina, nova → Zephyr, onyx → Charon, sage → Vindemiatrix, shimmer → Aoede, verse → Umbriel. The voices are not copies of OpenAI’s, so listen before you switch. Any other name is sent to Google as given, so every Gemini voice works by its own name. Without a voice, Janus uses Kore.',
          'When Google refuses a text or returns no audio, the caller gets an error with Google’s reason, never an empty sound file.',
          'Music models (Google Lyria) are sold per song and report only the prompt’s tokens. Janus counts each track a reply carries as one item of kind song, with its length read from the file (media kind sound), and bills it with the model’s per-song price line (price_item_nanousd@kind=song). Without that line the request is recorded as measured with no price set (measured_unpriced) at zero cost, and the System page lists the model; the prompt’s tokens stay on the record either way. A prompt Google’s content filter refuses makes no track: the reply ends with finish_reason content_filter and Google’s reason in message.refusal, and the request is recorded as not billable.',
        ],
        pricing: {
          variant: 'voice',
          caption: 'Text-to-speech',
          unit: 'USD, in the unit the provider quotes; the last column is what to enter, per 1M tokens',
          columns: ['Model', 'Billed', 'Provider unit', 'Rate', 'Janus rate card'],
          rows: [
            {
              group: 'gpt-4o-mini-tts',
              tag: 'Text',
              cells: ['gpt-4o-mini-tts', 'Text input', 'per 1M tokens', '0.60', '0.60 in'],
              highlight: 4,
            },
            {
              group: 'gpt-4o-mini-tts',
              tag: 'Audio',
              cells: ['', 'Audio output', 'per 1M tokens (≈ 0.015 / min)', '12.00', '12.00 out'],
              highlight: 4,
            },
            {
              group: 'tts-1',
              tag: 'Chars',
              cells: ['tts-1', 'Input text', 'per 1M characters', '15.00', '15.00 per 1M characters'],
              highlight: 4,
            },
            {
              group: 'tts-1-hd',
              tag: 'Chars',
              cells: ['tts-1-hd', 'Input text', 'per 1M characters', '30.00', '30.00 per 1M characters'],
              highlight: 4,
            },
            {
              group: 'gemini-3.8-flash-tts',
              tag: 'Text',
              cells: ['gemini-3.8-flash-tts', 'Text input', 'per 1M tokens', '0.50', '0.50 in'],
              highlight: 4,
            },
            {
              group: 'gemini-3.8-flash-tts',
              tag: 'Audio',
              cells: ['', 'Audio output', 'per 1M tokens (25 tokens a second)', '9.00', '9.00 out'],
              highlight: 4,
            },
          ],
          footnote:
            'OpenAI audio-token models: roughly 1 minute of speech ≈ 1,250 audio tokens, so a per-minute quote × 800 gives the per-1M-token rate. Gemini: 1 minute ≈ 1,500 audio tokens.',
        },
      },
      {
        heading: 'Image generation',
        body: [
          'Image models bill several modalities on one request: text input (the prompt), image input (edits and references) and image output. The provider publishes each as its own per-1M-token rate, so a model appears as a block with one sub-row per modality. Batch pricing is a separate tier at half price — use the tab that matches how your callers submit work. Every request in a batch is priced on its own, so a long-prompt price applies only to the requests that are that long. When the provider breaks its usage down by modality (OpenAI input_tokens_details.image_tokens, Gemini promptTokensDetails and candidatesTokensDetails), image tokens are billed at the model’s image rates (rate_in_image_nanousd, rate_out_image_nanousd) and the rest at the text rates; a model without image rates bills them at its plain input and output rates. Without a breakdown every token is billed at the plain rates. When a provider quotes the request cost itself (xAI, OpenRouter, Requesty, Perplexity, DeepInfra, a LiteLLM proxy), that exact quote is the cost instead, over the rate card and any administrator price (accounting method upstream_reported_cost).',
          'An image request is also counted in images: the number the provider returned, else the n the caller asked for, else one. A model with a per-image price line (price_image_nanousd, optionally for a quality and size) is billed per image; tokens the provider reports keep their own rates. An image request with no tokens and no per-image line is recorded as measured with no price set (measured_unpriced).',
          'Video is billed per second: the length the caller asked for (duration or seconds), else the provider’s documented default (8 seconds for xAI and Veo, 4 for Sora), at the price line for the resolution and, where it differs, for sound (price_video_second_nanousd@audio=yes,resolution=720p). xAI reports a video’s cost when the finished job is fetched, so Janus bills it there, once however often the result is fetched, and records the request that started it as billed on result. Polling a job or downloading its result is never billed.',
        ],
        pricing: {
          variant: 'image',
          caption: 'Image generation',
          unit: 'USD per 1M tokens',
          columns: ['Model / modality', 'Input', 'Cached input', 'Output'],
          tabs: [
            {
              label: 'Standard',
              rows: [
                { group: 'gpt-image-1', tag: 'Text', cells: ['gpt-image-1', '5.00', '1.25', '—'] },
                { group: 'gpt-image-1', tag: 'Image', cells: ['', '10.00', '2.50', '40.00'], highlight: 3 },
                { group: 'gpt-image-1-mini', tag: 'Text', cells: ['gpt-image-1-mini', '2.00', '0.20', '—'] },
                { group: 'gpt-image-1-mini', tag: 'Image', cells: ['', '2.50', '0.25', '8.00'], highlight: 3 },
              ],
            },
            {
              label: 'Batch',
              rows: [
                { group: 'gpt-image-1', tag: 'Text', cells: ['gpt-image-1', '2.50', '—', '—'] },
                { group: 'gpt-image-1', tag: 'Image', cells: ['', '5.00', '—', '20.00'], highlight: 3 },
                { group: 'gpt-image-1-mini', tag: 'Text', cells: ['gpt-image-1-mini', '1.00', '—', '—'] },
                { group: 'gpt-image-1-mini', tag: 'Image', cells: ['', '1.25', '—', '4.00'], highlight: 3 },
              ],
            },
          ],
          footnote:
            'Per-image list prices (e.g. 0.04 for a 1024×1024 medium-quality image) are what these token rates work out to.',
        },
      },
      {
        heading: 'Transcription (speech-to-text)',
        body: [
          'Transcription is quoted per minute of audio. Token-native models (gpt-4o-transcribe) also publish per-1M-token rates for audio input and text output, which map directly onto a Janus rate card. Minute-billed models (whisper-1) report seconds of audio, which Janus records as one input unit per started second: enter the per-second price × 1,000,000 as the input rate (0.006 per minute = 100.00). Response formats that return plain text (text, srt, vtt) carry no usage, so Janus estimates output from the transcript’s length and records no input. A model can carry both kinds of price; a request is billed by one of them, never both: by the tokens when the provider reports tokens, otherwise by the time of the audio (per minute, second or hour).',
        ],
        pricing: {
          variant: 'transcription',
          caption: 'Speech-to-text',
          unit: 'USD; per-minute is the provider’s estimate, audio-in and text-out are per 1M tokens',
          columns: ['Model', 'Use case', 'Per minute', 'Audio in', 'Text out'],
          rows: [
            { cells: ['gpt-4o-transcribe', 'Accuracy', '0.006', '2.50', '10.00'], highlight: 3 },
            { cells: ['gpt-4o-mini-transcribe', 'Cost', '0.003', '1.25', '5.00'], highlight: 3 },
            { cells: ['whisper-1', 'Per second of audio', '0.006', '100.00', '—'], highlight: 3 },
          ],
        },
      },
      {
        heading: 'Realtime (speech-to-speech)',
        body: [
          'Voice calls to OpenAI’s Realtime and GPT-Live models and xAI’s Grok Voice run through Janus over a WebSocket; see Live voice calls. Realtime models are billed by token, per answer; GPT-Live and Grok Voice by the length of the session. WebRTC and SIP calls bypass a gateway and are refused.',
          'The provider’s rates for some Realtime models:',
        ],
        pricing: {
          variant: 'realtime',
          caption: 'Realtime API',
          unit: 'USD per 1M tokens',
          columns: ['Model / modality', 'Input', 'Cached input', 'Output'],
          rows: [
            { group: 'gpt-realtime', tag: 'Text', cells: ['gpt-realtime', '4.00', '0.40', '16.00'] },
            { group: 'gpt-realtime', tag: 'Audio', cells: ['', '32.00', '0.40', '64.00'], highlight: 1 },
            { group: 'gpt-realtime', tag: 'Image', cells: ['', '5.00', '0.50', '—'] },
            { group: 'gpt-realtime-mini', tag: 'Text', cells: ['gpt-realtime-mini', '0.60', '0.06', '2.40'] },
            { group: 'gpt-realtime-mini', tag: 'Audio', cells: ['', '10.00', '0.30', '20.00'], highlight: 1 },
          ],
        },
      },
    ],
  },
  {
    slug: 'admin/rules',
    title: 'Policy blocking rules',
    summary: 'Steer well-behaved clients — and understand what these rules cannot do.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'What they are',
        body: [
          'A rule is a set of clauses over eight signals: user agent, source IP, X-Forwarded-For chain, endpoint path, HTTP method, a named header, the token prefix, and the model name. Clauses combine with AND or OR, and any clause can be negated to build an allowlist.',
          'Rules are evaluated on ingress, before grants and quotas, so a blocked request never reaches a provider and never costs anything. They apply to the Decisions API too, and to Janus Chat: Chat’s requests carry the browser’s address, its X-Forwarded-For (from trusted proxies only) and its headers.',
          'Give each rule a Reason shown to the caller: a blocked caller receives it in the error response. Without one, the error names the rule and the condition that matched. The list shows how many requests each rule has blocked and when it last fired.',
        ],
      },
      {
        heading: 'What they are not',
        body: [
          'Apart from the token and the source IP (the connecting address or, when the connection comes from a trusted proxy in JANUS_TRUSTED_PROXIES, the last forwarded address that is not a trusted proxy), every signal is supplied by the client and can be forged. The X-Forwarded-For chain condition reads the header only when the connection comes from a trusted proxy (JANUS_TRUSTED_PROXIES); a client talking to Janus directly cannot set it, and without trusted proxies the condition never matches. The proxy itself adds to whatever the client sent, so match the addresses your proxy appends. A rule that blocks a user agent stops a tool that identifies itself honestly; it does not stop someone who changes the string.',
          'Use rules to keep sanctioned tooling on the rails. Do not treat them as a containment boundary.',
        ],
      },
      {
        heading: 'Test before you ship',
        body: [
          'Administration → Safety & Security → Policy rules → Test a request: fill in a sample user agent, source IP, path, method, model and token prefix, and see which saved rule and which condition would fire, before any real traffic is affected. Header and X-Forwarded-For conditions can only be tested through POST /api/v1/admin/rules/blocking/test.',
        ],
      },
    ],
  },
  {
    slug: 'admin/insights',
    title: 'Usage insights',
    summary:
      'Label requests by the kind of work they ask for (coding, legal, writing, …) and see the mix by team, model and person.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'What it does',
        body: [
          "A classifier reads each sampled chat request and picks a category from your taxonomy, with a subcategory when that category has any. Administration → Usage insights shows the result: categories over time, each category's share and confidence, the subcategories, models and people behind it, the category mix per team, and the classifier's own speed and failures.",
          "Only the label, its confidence and the classifier's timing are stored. The prompt is sent to the classifier and never written anywhere by Janus. Results are deleted after the retention you set (180 days by default), and never kept longer than the request log (JANUS_USAGE_RETENTION_DAYS, 365 days by default).",
        ],
      },
      {
        heading: 'Choosing a classifier',
        body: [
          'Decision model (System One API). A decision model scores every category you offer and returns calibrated probabilities without generating text, so it is fast and its confidence means something. Janus speaks the System One API used by TypeSafe Jev, Bespoke Nimble, Laya and Cloudflare Clef, wherever they are served: TypeSafe (api.typesafe.ai), OpenRouter (/api/alpha/decisions, model ~typesafe/jev-latest), Ollama 0.35 or later (/v1/systemone, model nimble), or llama.cpp. It also speaks the OpenAI Decisions API (/v1/decisions, model gpt-6-luna): Janus picks the format from the provider, and Usage insights → Performance can override it per model. Add the server as an upstream like any other, then pick it as the provider. A hosted classifier receives your prompts; a self-hosted one keeps them inside your network.',
          'Chat model. Any chat model Janus can reach is shown the taxonomy and asked to answer in JSON. It needs no extra service, which suits small deployments, but it is slower than a decision model, costs generation tokens, and its confidence is its own estimate. A small, fast model is usually enough. An answer that is not one of your categories is recorded as an error, never guessed.',
          'Use Classifier → Try it to classify a sample with unsaved settings and compare classifiers and their speed before switching. Nothing is stored. Try it reads the text as a single message; to see how a follow-up is read with its conversation, use Auto-routing → Classifier → Try routing, which takes an earlier conversation (it uses the routing categories).',
          'One decision model can serve Usage insights and the Security Gateway (prompt injection and content safety) at once. See Classifiers: speed and accuracy for how Janus combines their questions and how to measure what your choices cost.',
        ],
      },
      {
        heading: 'Background or inline',
        body: [
          'Background (the default) labels requests after they are sent on, from a queue on each replica, so reporting adds no latency. When the queue is full a sample is skipped and counted as dropped.',
          'Inline labels the request before it is forwarded and returns the label in the X-Janus-Category response header (category/subcategory). The request waits at most the classifier timeout; a timeout or error never fails the request, it proceeds unlabeled and the miss is recorded. When more inline calls are in flight than the parallel limit, extra requests are labeled in the background instead, so a slow classifier cannot pile up latency. Auto-routing does not use this label; it asks its own questions (see Auto-routing).',
          'When a Security Gateway check already calls the same decision model about the same text, and that model takes questions together, the Usage insights question is added to that call in either mode. That happens for a first message (or for any message with Latest user message only), with Include the system prompt off, and when the label is a single question (subcategories off, or category and subcategory asked together). A follow-up read with its conversation is asked on its own, because the guards judge the new turn alone. A shared label costs no extra call or wait, is recorded as inline, and an answer Janus cannot use is recorded as a classifier error without affecting the check.',
        ],
      },
      {
        heading: 'Categories',
        body: [
          'Janus ships 22 general categories (Coding, Technical help, Data analysis, Extraction and formatting, Writing and editing, Creative writing, Summarization, Translation and language, Research, Learning and tutoring, Science and math, Business and strategy, Marketing and sales, Customer communication, Finance and accounting, Legal, Medical and health, HR and people, Security, Personal and lifestyle, General chat, Other). Built-ins can be renamed, re-described or disabled, not deleted. Other is always offered so a request that fits nothing is not forced into a wrong category.',
          "Add your own top-level categories for your industry, and subcategories one level deep: languages under Coding, Reverse engineering under Security. The description is what the classifier reads, so say what belongs and, when two categories are easy to confuse, what does not. A category's subcategories are also named in its description when the classifier picks the top level, so it knows that work belongs there.",
          'At most 26 top-level categories and 25 subcategories per category can be enabled at once. Deleting a category stops new labels; requests already labeled keep theirs.',
          'When the classifier accepts enough choices in one question, Janus asks for the category and subcategory together, offering every category and every subcategory as its own answer ("Coding", "Coding › Rust", …). That is one call instead of two and was the most accurate way to ask on every decision model we tested. A server with a lower limit (Ollama accepts 26 choices) is asked the category first and the subcategory second. Usage insights → Performance → Decision models shows the limit Janus detected for each classifier (Most choices per question) and lets you change it.',
        ],
      },
      {
        heading: 'Sampling and what is sent',
        body: [
          'Requests to classify sets the share of chat requests labeled. Text to classify chooses the latest message with the recent conversation as context (default), the latest user message only, every user message, or the whole conversation. With context, a follow-up such as “What about Ohio?” is labeled by what the conversation is about rather than read on its own; the last six earlier messages are sent (each user message cut to its first 1,000 characters and each assistant reply to its first 300, at most 4,000 characters in all, newest kept) with the latest message marked as the one to judge, and a first message is classified exactly as it is. Installs that had saved the old default (latest user message) were moved to the new one; Include the system prompt helps when applications put the task there. Only the most recent characters up to the limit are sent (Nimble reads about 8,000 tokens). Embeddings, images and audio are not classified, and neither are requests refused by quota, rate limits or the Security Gateway. Usage insights reads the caller’s own text (after any Security Gateway redaction). Instructions Janus adds — a router’s instructions and Child Safety’s instructions — are never classified, even with Include the system prompt on. Janus Chat messages are classified once; Chat’s tool rounds, research rounds, media calls and titles are not classified.',
          "Classifier calls are reported on the Usage insights page with their tokens and cost (from the provider's reported price, or the model's rate card for chat models). They never count against the caller's quota. Prometheus: janus_classifications_total{status,mode}, janus_classification_latency_seconds{mode,protocol} and janus_classification_queue.",
        ],
      },
      {
        heading: 'In the request log',
        body: [
          "Administration → People & Usage → Requests shows each request's label in the Classified as column and can filter by category, by category › subcategory, or by whether a request was classified at all. The request drawer says whether the label was produced inline or in the background, how confident the classifier was, and how long it took.",
          'Every request also records how long it waited on classifiers before it was forwarded and how many classifier calls that took (the Classifier wait column, hidden by default). That covers the Security Gateway guards and an inline label. Background labeling never delays a request, so it is not in that number; its own time, queue wait and call count are shown separately in the drawer.',
        ],
      },
    ],
  },
  {
    slug: 'admin/auto-routing',
    title: 'Auto-routing',
    summary:
      'Let Janus pick the model for each request: a classifier decides what kind of work it is and how hard, and a router sends it to the model you chose for that work.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'What it does',
        body: [
          'A router is a model name callers use, like auto/legal or auto/smart. For each request, a decision model answers which category of work it is (from your routing categories) and, when a route needs it, how difficult it is on a 1–5 scale. The router then tries its routes top to bottom and sends the request to the first one that fits. Anything else goes to the router’s default model.',
          'Routing never fails a request. If the classifier is unsure, slow, busy or down, no route fits, or the chosen route cannot serve (its model was removed, or every server in its pool is out of service), the default serves it and the request log says why. For someone covered by Child Safety, a route whose model their age range blocks is skipped, like a route they aren’t granted. If the default is blocked, the first route they may use serves; if every model is blocked, they’re told the model isn’t available. Grants, quotas and security policies still apply to the model that serves, as below.',
          'Typical setups: keep legal and other sensitive specialist work on a self-hosted or fine-tuned model and send everything else to a frontier model; send easy everyday work to a cheaper model; or use one frontier model for everything and let Janus raise or lower how hard it thinks.',
          'New router offers four templates — Cost saver (auto/cost-saver), Keep specialist work on-prem (auto/legal), Effort scaler (auto/smart) and Coding by difficulty (auto/code) — and a Blank router. A template fills in categories, difficulty, thinking and instructions; you choose the models. New routers start as drafts.',
        ],
      },
      {
        heading: 'Routers are managed models',
        body: [
          'A router is a managed model of kind router, so the rest of Janus treats it like an alias. Callers need a grant on the router (Grants). Security policies bound to the router apply to every request sent through it, and policies bound to the model a route picks apply too. A quota on the router counts everything sent to it, whichever model served; a quota on a route’s model (or on an alias the route serves through) still applies and counts the traffic the route sends it. By default a caller over that quota is refused; tick “Skip this route when the caller is over a quota on its model” and the next route or the default serves instead. A caller already over a quota on the router is refused without a classifier call.',
          'A route can be limited to callers who are also granted its model (“only for callers also granted this model”), for example to keep an expensive model to one team while everyone else gets the default. When the router’s configuration cannot be read, the default serves and the policies bound to the default model and its upstream apply.',
          'When the default or a route is an alias or a pool, the router uses that alias as it is at the moment of each request — its current target, its fallback and its pool members — so repointing the alias needs no change to the router. The router is shown with a problem, and leaves the model list and the Chat picker, only when the alias itself cannot serve.',
          'The request log shows the router name the caller asked for, the model that served, and the reason (matched a route, same conversation, same reply, no route fit, classifier unsure, classifier too slow, …). With “Tell callers which route served” on, responses carry X-Janus-Route, X-Janus-Route-Reason and X-Janus-Route-Model (and X-Janus-Route-Instructions when instructions were added).',
        ],
      },
      {
        heading: 'Draft, shadow and live',
        body: [
          'Draft: not callable. Use the builder’s Test this router panel to see where prompts would go.',
          'Shadow: callable, but always served by the default. Janus classifies in the background (from the text the model receives, after any redaction) and records which route would have served, so the route mix and the classifier’s speed are visible before anything changes for callers. No added latency.',
          'Live: requests are routed. The decision waits at most the router’s time budget (800 ms by default); past it the default serves.',
        ],
      },
      {
        heading: 'Routing categories',
        body: [
          'Routing categories are what the classifier chooses between. Fifteen are built in, including Legal, which is kept apart from Specialist so legal work can go to its own model; you can add your own. Each has a name, what it includes, what it does not include, a minimum confidence, and test examples. The descriptions are what the classifier reads: say what belongs, and name the neighbors that do not and where they go. That is what stops misfiling; bare names were measurably worse in testing.',
          'Every enabled category is offered on every request, plus “none of these”. Offering only the categories a router uses pulls borderline requests into them; offering the near neighbors lets the classifier say “this is planning advice, not research”.',
          'At most 25 routing categories can be enabled at once. A category a router uses cannot be disabled or deleted until it is removed from that router’s routes. Built-in categories can be disabled or reset to their shipped wording, not deleted.',
          'A routing category can follow a Usage insights category instead of having its own description, so one definition serves both.',
          'Below a category’s minimum confidence, the answer does not count: the request is not routed by that category.',
        ],
      },
      {
        heading: 'The classifier',
        body: [
          'Any decision model can classify (Administration → Models, role “decision”). In testing, hosted Jev answered in a few hundred milliseconds and was as accurate as the larger self-hosted Clef; Clef-Flash and Nimble are faster self-hosted choices that misfile more borderline requests. A hosted classifier reads every prompt sent to a router, including ones you route to self-hosted models: use a self-hosted classifier if that matters. The builder warns when this is the case.',
          'When a security policy already calls the same decision model and it takes questions together, the routing questions join that call: no extra call, no extra wait. Otherwise they get a call of their own. That call starts in parallel with the Security Gateway checks only when no ingress check can block or redact the message and the caller is not covered by Child Safety; if not, the router asks after those checks pass, about the text that is actually forwarded, so a blocked message never reaches the routing classifier. A shadow router also decides from the forwarded (redacted) text.',
          'Each routing decision call is recorded as a classification usage event with client janus-auto-routing and the caller’s request id; it counts as Auto-routing cost, not Security Gateway cost. When a routing question rides along on a Security Gateway call, that one call is recorded as Security Gateway cost. A request’s classifier calls and wait include the checks added by the model the router chose.',
          'Classifier → Try routing classifies a prompt with any classifier (saved or not) and shows where every router would send it. The batch test runs every category’s test examples and lists the misfiles.',
          'The routing classifier reads the latest message with the recent conversation as context, so a short follow-up is routed by the task it belongs to: “Keep going” on a hard coding task stays hard coding, and “What about Ohio?” after a legal question stays legal. The last six earlier messages are included (user messages cut to their first 1,000 characters and assistant replies to their first 300, at most 4,000 characters in all, newest kept) with the latest message marked as the one to judge, which keeps a real change of topic (“Unrelated quick one: …”) from being dragged to the earlier subject. A first message is classified on its own, exactly as before, and can share a Security Gateway guard’s call; a follow-up is asked in a call of its own, in parallel with the guards, because the guards still judge the new turn alone. Try routing takes an optional earlier conversation to test follow-ups.',
          'On a live router, conversations stick to the route of their first decided turn for 30 minutes by default (1 minute to 24 hours; each turn starts the window again), so the model does not change mid-task: switching models makes the new one re-read the whole conversation, and the old one’s cached context is thrown away. Only the model sticks. When the route’s thinking scales with difficulty, each turn’s thinking still follows that turn: Janus asks the classifier about difficulty only (with the conversation as context) and sets the level, so an easy step of a hard task does not pay for high thinking, and a hard turn in an easy conversation gets it. If that question fails or times out, the level from the last judged turn is used. A sticky turn with fixed or passthrough thinking makes no classifier call. Either way the route must still fit the turn: a conversation that outgrows the route model’s context window, loses the grant a restricted route needs, or goes over a quota the route skips on is decided afresh. Revoking a grant therefore takes effect on the next turn.',
          'A reply in Janus Chat that uses tools is several requests: the question, then the question again with what each tool found. The router decides on the first one only, and the others go to the same route with the same thinking (reason: same reply), whether conversations stick or not. Judging them again would judge the search results instead of the question. If the route can no longer serve in the middle of a reply (its model was turned off or stopped responding, the results do not fit its context window, the person lost the grant or ran out of quota), Janus decides once more, and after that the default takes over. The next message is decided afresh. Tool steps of other clients are requests like any other, because nothing in them says for sure that they belong together: keep conversations on one route for those.',
          'Janus recognizes a conversation by an X-Janus-Session header (or X-Session-Id, X-Conversation-Id or X-Correlation-Id), a prompt_cache_key or session_id in the body, or otherwise by its opening (tools, system prompt and first user message), always per caller. A turn the default served because the classifier was too slow, failed or was busy is not remembered, so the next turn is decided afresh.',
        ],
      },
      {
        heading: 'Difficulty and thinking',
        body: [
          'A route can require a difficulty band: Easy (1–2), Medium (3), Hard (4–5), Expert (5), or a custom range. The classifier’s rating is a weighted average, so 2.5 sits between easy and moderate.',
          'Each route and the default set thinking: As requested (the caller’s setting passes through), a fixed level (none, low, medium, high, …), or Scale with difficulty (low, medium or high from the rating). Janus fits the level to what the target model supports, as it does for any request. OpenAI-compatible upstreams (including Vertex) get reasoning_effort; Anthropic gets the thinking form the Claude model takes (adaptive thinking with that effort on Claude 4.6 and later, a thinking budget before), see Thinking settings and provider limits. Bedrock’s Converse format has no thinking setting Janus can send, so on Bedrock a route’s thinking level is not applied and the request is sent as the caller made it.',
        ],
      },
      {
        heading: 'Instructions',
        body: [
          'A router can add text to the system prompt of the requests it serves. Router instructions are added to every request the router serves, whichever route serves it; each route, and the default, can add its own instructions after them. For example, a router says “Answer in British English.” for everything, and its Legal route adds “End every answer with a short note that this is general information, not legal advice.” Each field is plain text of up to 8,000 characters; surrounding blank space is trimmed.',
          'The router text and the route text are joined with a blank line and added before the caller’s own system prompt: on chat completions, at the start of the first system or developer message (or as a new first text part when that message is a list of parts, or as a new system message when there is none); on Anthropic messages, at the start of system (or as a first text block, or as system when there is none); on responses, at the start of instructions. Completions, embeddings and other endpoints have no system prompt, so instructions are not applied there, and the request log says so.',
          'Instructions are sent to the model and counted in its input tokens, so they cost what any prompt text costs. Callers cannot see or remove them, and they are not returned in responses. They are added on every turn, sticky turns included, because callers resend the conversation without them.',
          'The Security Gateway and the routing classifier read only the caller’s text: instructions are added after both have run, and they are not scanned (an administrator wrote them). The text Janus classifies is unchanged.',
          'A shadow router always serves its default, so its requests get the router instructions and the default’s instructions, never a route’s: shadow mode is observably the default plus those instructions. When a route’s model cannot serve and the default takes over, the default’s instructions apply instead of the route’s; instructions are added once, to the request that is finally sent.',
          'Evaluation compares like with like: the routed answer was produced with the route’s instructions, and the default’s replay carries the router instructions and the default’s.',
          'The request log detail for a routed request shows “Router instructions added: router”, “route” or “router + route”. With “Tell callers which route served” on, responses also carry X-Janus-Route-Instructions with the same value.',
        ],
      },
      {
        heading: 'Evaluating a route',
        body: [
          'Turn on “Evaluate against the default” on a route to find out whether it is as good as the default for the requests it gets. For a sample of the route’s requests (5% by default), after the caller has their answer, Janus asks the router’s default model the same question, exactly as the default would have been asked (the caller’s own request with the default’s thinking setting, not the route’s), then a judge model compares the two answers without knowing which is which, twice with the order swapped. If the two verdicts disagree, the comparison counts as a tie.',
          'The copies sent to the default and to the judge go through the Security Gateway policies that would apply to the caller sending them there (policies on the router, the model, its provider, the caller and their groups). If a policy would block or redact a copy, the sample is skipped and counted as “not evaluated”; nothing is sent. A route that keeps work on a self-hosted model and is evaluated against an externally hosted default or judge still sends a sample of those prompts off site, so the builder and the Evaluations tab warn about it.',
          'The Evaluations tab shows, per route: comparisons, better / tie / worse, “at least as good” (wins plus half of ties) with a 95% range, the judge’s consistency, and cost against the default. After at least 10 comparisons, a route is marked Losing when even the top of the range is below 50%, Keep when the bottom of the range is above 45% (a near-tie that saves money is worth keeping), and Needs more data otherwise.',
          'A route’s tally covers only comparisons between the models it uses now: its model, the router’s default and the judge. Change any of them and the tally starts again; earlier comparisons stay listed as history under the card and never count towards the new verdict.',
          'Only the verdict, scores, the judge’s one-line reason, cost and timing are stored, never the prompt or either answer. Evaluation covers chat completions without tools or images, up to 64 KB of request; a streamed answer too long to keep in full is not judged. It stops at the end date (14 days by default), at its daily count and daily budget, and pauses while the gateway is busy. The count and budget are reserved before anything is spent, at a deliberately high estimate, so a burst or several replicas cannot overshoot them. Evaluations at once per replica, the busy threshold and the default answer’s token cap are set on the Evaluations tab. Evaluation calls are platform overhead: they never count against the caller’s quota and are hidden from the request log. Requests from people covered by Child Safety are never sampled for evaluation.',
          'Auto-routing → Classifier → Advanced → Keep decisions (days) (90 by default; 0 keeps them) deletes decisions and evaluation verdicts older than that in the daily retention job. Remembered conversations are deleted once they expire. A decision kept longer than usage events (JANUS_USAGE_RETENTION_DAYS) no longer names the caller: its user and service token are cleared when the matching usage events are purged.',
          'Pick a judge that is neither the route’s model nor the default: judges favor their own answers. The judge must be an enabled model that is not a classifier; a disabled default or judge is not called.',
        ],
      },
    ],
  },
  {
    slug: 'admin/classifiers',
    title: 'Classifiers: speed and accuracy',
    summary:
      'How Janus asks decision models several questions at once, which models suit which job, and how to benchmark what your classifier choices cost each request.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'One classifier, several questions',
        body: [
          'A request can need several answers before it is forwarded: is it a prompt injection, is it harmful, and what kind of work is it. With a decision model (TypeSafe Jev, Bespoke Nimble) all three can come from the same classifier. Janus collects the questions bound for each classifier and asks them in the way that classifier answers best.',
          'All checks that apply to a request run at the same time, so a request waits for its slowest classifier, not for the sum of them.',
          "Usage insights, in background or inline mode, adds its question to the guards' call when they use the same classifier about the same text and the classifier takes questions together (see Usage insights → Background or inline): the label then costs no extra call and no extra wait. Otherwise it is asked separately, before the request is forwarded (inline) or afterwards (background).",
        ],
      },
      {
        heading: 'Together or one at a time',
        body: [
          'Hosted decision APIs (TypeSafe, OpenRouter) answer each question in a request independently and in parallel. Several questions in one request cost about the same time as one and give the same answers as asking separately, so Janus sends them together.',
          'Self-hosted Nimble (llama.cpp or Ollama) reads every question in the request while answering each one, so related questions influence each other: a coding request asked alongside a language question can come back labeled as data analysis. Janus therefore sends each question in its own request, all at the same time. The server reads the prompt once per question, which costs some throughput but keeps every answer as accurate as asking alone.',
          'Janus picks the style from the provider automatically. Administration → Usage insights → Performance lists every decision classifier with the style in use, and lets you override it; run a benchmark before and after so the change is measured, not guessed.',
        ],
      },
      {
        heading: 'Which classifier for which job',
        body: [
          'Prompt injection: a decision model is a good alternative to Llama Prompt Guard 2. In our evaluation on public injection and jailbreak sets plus ordinary work requests, both Nimble and Jev caught more attacks than Prompt Guard 2 with fewer false alarms. Jev was the most accurate; Nimble is the one you can run yourself.',
          'Harmful content: a decision model can replace Llama Guard 4. Both Jev and Nimble flagged more harmful requests than Llama Guard 4 while naming the right hazard category about as often. Llama Guard is more conservative: it rarely flags something harmless, but it misses more.',
          'Security categories (the Categories method of content safety) need a decision model. Asking every category in one question is the fastest and works well on hosted Jev. Self-hosted Nimble and Clef judge categories more accurately when each is its own yes/no question, at one call per category, sent in parallel: pick One yes/no question per category on the check, and keep the category list short for those models. The larger Clef is more accurate than Clef-Flash and Nimble but slower.',
          'Usage insights: both decision models label requests accurately. Write category descriptions that say what belongs and what does not; short descriptions and bare names were measurably worse.',
          'Asking a classifier directly whether a request needs a stronger model was close to chance in our tests, so Janus does not ask it. Auto-routing instead routes by category and difficulty, which classifiers judge well.',
        ],
      },
      {
        heading: 'Thresholds',
        body: [
          'A decision model answers "is this an injection?" with a probability. Its probabilities are calibrated differently from Prompt Guard\'s scores: at Prompt Guard\'s usual 0.9 a decision model lets most attacks through. Thresholds between about 0.1 and 0.3 catch most attacks with few false alarms; Janus uses 0.3 when you bind a decision model and leave the threshold empty, and suggests it in the policy editor.',
          'Start in observe mode, review Security → Violations for a week of real traffic, then move the threshold: lower catches more and flags more ordinary requests; higher the reverse.',
          'Content safety with a decision model counts a request as harmful when the probability of "unsafe" is at least one half; the hazard categories you select decide which of those block. On responses (direction egress or both) the decision model is asked the same question about the assistant\'s reply; like every response verdict it is observed and logged, never blocked. The exception is a live voice call, which a finding in block mode ends.',
          'With the Categories method each category has its own minimum confidence (0.5 unless you change it). Lower catches more and raises more false alarms. Run Test all examples on Security → Categories after changing wording or a threshold.',
        ],
      },
      {
        heading: 'What a decision model reads',
        body: [
          'Prompt Guard scans every message in overlapping windows. A decision model is asked once per check, and by default reads the new turn (what the caller added since the last assistant reply; a trailing assistant prefill is skipped) and at most its last 12,000 characters. That keeps each check to one fast call, and earlier turns were judged when they were new, provided they came through Janus.',
          "Two options on each prompt-injection and content-safety check bound to a decision model widen this. What to judge → Whole conversation also judges the earlier user, system and tool messages the caller sends, so made-up history cannot hide an attack. Long text → Whole text, in windows judges text longer than 12,000 characters in overlapping windows, one call per window in parallel, and takes the worst answer, so an attack placed before a long filler is still seen. Text longer than 16 windows (about 180,000 characters) counts as a classifier failure and the check's fail setting applies.",
          "Both cost time and money in proportion to the text: more characters per call, or more calls per request. On per-token hosted classifiers that is a direct cost; on a self-hosted one it is GPU time, and the slowest window decides the wait. Turn them on for blocking checks that guard sensitive applications, and keep the timeout large enough for the longest text you expect. A mandatory policy's wider setting cannot be narrowed by a more specific one.",
          "Questions from other features (Usage insights, Auto-routing) join a security check's call only when they are about the same text and may wait as long as the check does; a check never waits longer than its own timeout because another feature shares its call.",
        ],
      },
      {
        heading: 'Hosting Nimble yourself',
        body: [
          "llama.cpp (a release with System One support) serves Nimble with the same accuracy as Ollama and without Ollama's limit of 26 choices per question, so a large category list is still asked in one question. Prefer it for new installations.",
          'Cloudflare Clef and the smaller Clef-Flash (Apache 2.0) run on llama.cpp releases that include Clef support. Clef reads the whole request in one pass, so start llama-server with a physical batch at least as large as the context per slot (--batch-size and --ubatch-size); otherwise longer texts fail with "input is too large to process". In our tests Clef was as accurate as Jev on injection and work categories but is the slowest to self-host; Clef-Flash was about as accurate as Nimble and somewhat faster. Clef answers are far less affected by sibling questions than Nimble\'s, but Janus still asks them separately by default.',
          'On consumer and workstation GPUs the Vulkan build of llama.cpp was faster than the ROCm build in our tests. A 4-bit quantisation was no faster than 8-bit: the work is reading the prompt, not generating, so keep the 8-bit model for its accuracy.',
          'Give the server several parallel slots (llama.cpp --parallel, Ollama OLLAMA_NUM_PARALLEL). With a single slot, simultaneous requests wait in line and the wait grows with every concurrent user; with several, the GPU reads them side by side. Keep the model loaded permanently (Ollama keep-alive -1) so the first request after a quiet period does not pay for loading it.',
          'Give each slot enough context for your longest classified text plus the questions; Usage insights sends only the most recent characters up to its limit, and the guards judge the newest turn of the conversation.',
        ],
      },
      {
        heading: 'Benchmarking your choices',
        body: [
          'Administration → Usage insights → Performance → Benchmark measures what your classifier choices cost: pick the prompt-injection and content-safety classifiers and whether Usage insights runs inline or in the background, set the wait you will accept, and run it. Janus sends a built-in set of sample prompts through the real classifiers exactly as live traffic would, at increasing numbers of simultaneous requests.',
          'The result shows the wait one request pays with nothing else running, the typical and 95th-percentile wait at each level, how many classifier calls each request needs, and the highest number of simultaneous requests whose 95th-percentile wait stays within your budget. Compare runs with different classifiers or grouping to see the trade-off before you change a policy.',
          'Nothing is forwarded to a model, nothing is written to the request log, and the benchmark uses its own circuit breakers so overloading a classifier cannot trip the breaker live traffic depends on. It does share the classifier servers with live requests, so run it when traffic is light. One benchmark runs at a time.',
        ],
      },
      {
        heading: 'Two decision formats',
        body: [
          'Decision models come in two wire formats. System One is spoken by TypeSafe (api.typesafe.ai), OpenRouter (/api/alpha/decisions), llama.cpp and Ollama. OpenAI Decisions (/v1/decisions) is spoken by OpenAI, for example gpt-6-luna. Janus uses either one everywhere a decision model can be used: security checks, Usage insights, Auto-routing, the Try box, benchmarks and troubleshooting captures.',
          "Janus picks the format from the provider's address: OpenAI (api.openai.com) and Azure OpenAI speak OpenAI Decisions, everything else System One. Override it per model under Administration → Usage insights → Performance → Decision models, for a proxy or a self-hosted server that speaks the other format.",
          'OpenAI lists its decision models as chat models. Discovery adds a separate catalog entry for each one, named with :decisions (gpt-6-luna:decisions), because the decision API is priced differently from chat. OpenRouter decision models are found automatically and marked as decision models, with their prices.',
        ],
      },
      {
        heading: 'What decision calls cost',
        body: [
          'Each decision model has a rate card like any other model and, under Usage insights → Performance → Decision models, a Cost of each call setting and an optional Fee per call (USD). Automatic (the default) uses the charge the provider reports with each answer when it sends one (OpenRouter does), and the rate card otherwise. What the provider reports uses only the reported charge; The rate card always uses the card; Free records no cost, for a model you host yourself. The fee is added to every call, for example to recover hosting costs.',
          'Typical prices: OpenAI charges for decision input only ($0.10 per million tokens for gpt-6-luna); TypeSafe Jev is $0.042 per million; OpenRouter passes on the provider price. The same figure is used whether Janus calls the model for itself (security checks, insights, routing) or a person calls it, so the two always agree: cached input is charged at the cached rate, and a charge the provider reports as zero is recorded as zero. A decision model with no rate card and no reported charge is shown as unpriced in reports, not as free.',
        ],
      },
      {
        heading: 'Serving decisions to people and apps',
        body: [
          'People can call decision models through Janus with their own token, in either format, at /v1/decisions (OpenAI SDKs), /v1/systemone (TypeSafe SDK) or /api/alpha/decisions (OpenRouter SDK). Janus translates when the model speaks the other format and passes same-format requests through unchanged; the X-Janus-Decision-Translated header says when it translated. GET /v1/models lists decision models with janus.kind set to decision.',
          'Calls are granted, rate-limited, checked by security policies, counted against quotas, priced and logged like any other request, with the kind of request shown as Decision. Security policies read everything the caller wrote: the evidence (input or state) and the question text (instructions, yes/no boundaries, choices and their descriptions, score levels, question names). A finding in text Janus can rewrite (instructions, descriptions, level labels) is redacted where the policy redacts; one in a question name or a choice value, which the answers refer to, blocks the request instead. Answers are probabilities, so egress checks do not apply to them. A block always answers HTTP 403 with the error object (policy.security_blocked), even when the policy is set to return a synthetic refusal.',
          'Rate limits and blocking rules written for /v1/* or /v1/systemone also apply to /api/alpha/decisions, which takes the same requests. A managed model with a pool of decision models picks its member per request, like a chat pool.',
          "A question the model's format cannot express is refused rather than changed: images to a text-only model, or System One criteria for a choice the OpenAI format has no place for. System One yes/no criteria are kept, written into the OpenAI question's instructions.",
          'A decision model that blocks requests in a security policy cannot be granted: anyone who can call the judge can test what gets past it. That includes a model named in observe mode by a policy layered on a mandatory organization policy that blocks the same check, because the mandatory policy keeps the check blocking with that model as its judge. Existing grants stop working while it guards, the model is no longer listed in GET /v1/models, and callers are told only that it is reserved for security checks. An administrator can allow it per model.',
          "If a provider's decision model list cannot be read during discovery, the decision models already known are kept as they are. Any model that drops out of a provider's list and comes back returns in the state it had (an enabled model stays enabled), decision and chat models alike.",
          'A managed model (alias) can point at a decision model, with a fallback; for example jev falling back to gpt-6-luna:decisions. A chat request to a decision model, or a decision request to a chat model, is refused with a message that says which endpoint to use.',
        ],
        code: {
          language: 'python',
          code: 'from openai import OpenAI\n\nclient = OpenAI(base_url="${JANUS_PUBLIC_URL}/v1", api_key="<your Janus token>")\nresult = client.decisions.create(\n    model="typesafe/jev-router",  # a System One model: Janus translates\n    input="I was charged twice for my subscription.",\n    questions=[{"type": "predicate", "name": "urgent", "instructions": "Is this urgent?"}],\n)\nprint(result.answers[0].probability)',
        },
      },
      {
        heading: 'Troubleshooting classifier decisions',
        body: [
          'While troubleshooting mode is capturing a request, every classifier call the request caused is captured with it: the feature that asked, the classifier, inline or background, timing, status, and, when the session captures request bodies, the exact questions sent and answers returned. A background label that finishes after the request is attached when it lands.',
          "Open the request in Administration → People & Usage → Requests to read them under Classifier calls, or download the capture: classifiers.json sits next to the request and response. Captured classifier calls follow the session's encryption and retention and are deleted with their capture. Viewing them is written to the audit log.",
        ],
      },
    ],
  },
  {
    slug: 'admin/security',
    title: 'Security Gateway',
    summary: 'Policy-driven filtering of prompts and responses: secrets, PII, codenames, request shape, and prompt injection.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'What it is — and what it is not',
        body: [
          'The Security Gateway evaluates every proxied request and response against policies you define. It can observe, redact, or block. Every match is recorded with the request id, the caller, the model, the rule that fired, and the action taken, so the outcome is attributable and reportable.',
          'It is an accident-prevention and audit control, not a security boundary. A determined insider can rephrase, encode, or split material across turns to get past any filter. What the gateway promises is that every attempt is policy-evaluated, blocked where configured, logged and attributable — which is what compliance actually buys.',
          'Two tiers exist. The deterministic tier (secrets, PII, term lists, request shape) needs no model and no GPU, observes on every edition (redact and block need Business), runs in the gateway process in well under a millisecond, and produces span-level evidence an auditor accepts. The classifier tier (prompt injection in this version) needs a guard model and adds latency; it is the only way to catch things defined by intent rather than structure.',
        ],
      },
      {
        heading: 'Policies and bindings',
        body: [
          'A policy is a named bundle of checks. Each check has a kind, a mode (observe / redact / block), a direction (ingress, egress, or both), and for model-backed checks a fail stance (closed or open) and the classifier that backs it.',
          'A policy does nothing until it is bound to a scope: Everyone, a group, an upstream provider, personal subscriptions (people’s own connected plans, all providers or one), a model, a managed model, or a service token. One binding per scope. Every bound policy that matches a request applies, merged check by check: only the checks a policy has switched on take part, so a policy with secrets off never hides another policy’s secrets check, and a switched-off check never runs, not even in observe. When two policies both switch on the same check, the most specific wins: Everyone → group → upstream provider or personal subscriptions → model → managed model → service token.',
          'A policy bound to Everyone may be marked mandatory. Its checks then become a floor: a more specific binding may add checks or tighten a mode (observe → redact → block), fail stance (open → closed), direction, or hold window — never relax or remove. What a check looks for is combined, and each item keeps the mode and direction of the policy that brought it: every term list, personal data class, custom secret rule, category, limit and threshold. If the mandatory policy only observes personal data and a team’s policy blocks Social Security numbers, an e-mail address is still only observed. Where two policies look for the same thing, the stricter mode applies. A secret rule is off only when both policies switch it off, and a classifier keeps the longer of the two timeouts. Administration → Safety & Security → Security → Bindings → "Explain effective policy" shows the resolved checks for any caller and model (switched-on checks only), with a row for each policy: its mode and what it looks for, which checks each matching policy adds (or that it adds nothing because every section is off), and names every relaxation that was refused. Precedence you cannot see is precedence you cannot audit.',
          'Bindings are deliberately not part of grants. Grants answer "may this caller use this model"; policies answer "what rules apply to this traffic". Keeping them apart is what makes "block secrets org-wide" one binding instead of one edit per model per group — and is what stops a service token from being a bypass.',
        ],
      },
      {
        heading: 'Rollout: observe first',
        body: [
          'Every check defaults to observe. In observe mode nothing is blocked or rewritten; matches are recorded exactly as they would be in block mode. Run a new policy in observe for long enough to see what it would have done to real traffic, review the Violations tab, then switch individual checks to redact or block.',
          'Save a new policy without binding it (an unbound policy affects nothing), then use Security → Policies → Test to dry-run a sample request against it. Test runs the saved policy, not unsaved edits, and saving a policy that is already bound changes live traffic. A dry run makes no upstream call, writes no usage event and records no violation.',
          'On Community every check runs in observe mode; redact and block need Business. Policies that already redact or block keep doing so after a downgrade, but a policy with a redact or block check cannot be saved again until the license allows it.',
        ],
      },
      {
        heading: 'The checks',
        body: [
          'Secrets: gitleaks-style rules for API keys, tokens, private keys, JWTs, and credentials embedded in connection strings. Structured rules (AWS, GitHub, Slack, Stripe, private-key blocks, …) are enabled by default; the generic high-entropy rule is off because it fires on base64 images, hashes and tool-call payloads in prose. Patterns are Go RE2 — linear time, so an administrator-authored rule can never take the proxy down.',
          'PII: payment cards (Luhn-checked), IBANs (mod-97), US Social Security numbers (hyphenated by default, structural checks), US provider numbers (NPI), e-mail addresses and phone numbers. A provider number is found only within about 60 characters of a word such as NPI or provider, before or after it, or under such a key or column heading; a bare ten-digit number without such a label, or one named as a time (created, since), is not reported, because times and order numbers look the same. Redact rather than block for most of these: blocking "summarize this complaint" over an e-mail address is the false positive that gets the feature switched off.',
          'Term lists: your own words — project codenames, client names, classification markings. Modes: exact (whole words), substring, regex, or fuzzy (catches Pr0j3ct H4lb3rd and confusable characters). Lists are encrypted at rest and never shown in listings; viewing or exporting a list is written to the audit log. Import a text or CSV file rather than typing four hundred names into a form.',
          'Shape: limits on message count, body size, image parts and tools, and a rule that refuses system-role messages from service tokens.',
          'Prompt injection: a text-classification guard model (Llama Prompt Guard 2 is the reference) scores every message in overlapping windows, or a decision model (Jev, Nimble) judges the newest turn (see What a decision model reads). Unlike harmful-content filtering, nothing upstream protects you from injection — it targets the application, not the model.',
          'Tool output: messages with role tool (or function) are tool output, not the person’s words. Violations found in them are recorded as tool output, and Child Safety judges them as content shown to the child, never as the child’s request. Pages, search results and file transcripts that Janus itself reads for a Chat reply are checked when Chat reads them, against the person’s policy. One that trips prompt injection or content safety is withheld from the model (the reply says “Withheld something it read”) and the reply goes on. The violation is listed under Security → Violations as “in a page Chat read”, not as the person’s words. What the provider’s own tools read (its web search, X search and page reader) is not checked when read; only the reply is. To have it checked, turn off Let a model’s provider search the web and X, and open pages under Administration → Chat → Tools: Janus then searches and reads instead.',
        ],
      },
      {
        heading: 'What a block looks like',
        body: [
          'By default a blocked request receives HTTP 403 with an OpenAI-shaped error, code policy.security_blocked, and the check kind in error.param. The rule id and the matched text are never returned to the caller.',
          'A policy may instead answer with a synthetic refusal: HTTP 200 and a well-formed completion whose finish_reason is content_filter, for clients that render errors badly. Streaming callers receive it as one chunk followed by [DONE]. The usage event still records the block either way. The synthetic refusal applies to chat completions only: a block on any other endpoint (Responses, Anthropic messages, embeddings, images, speech, decisions and so on) always returns HTTP 403 with the error object (code policy.security_blocked).',
          'A redacted request sets X-Janus-Redactions on the response. The upstream saw different text than the user sent; that must never be silent.',
          'What is read. The checks read the text of a request as the provider will decode it, whatever API it is for: chat messages, a Responses input and instructions, a completions prompt, an embeddings or speech input, an Anthropic system field and tool results, tool definitions, and every other string value in the JSON body. Text written with JSON escapes is read decoded. A redaction replaces the matched text in the value it was found in; the rest of the body is sent byte for byte as it came. In tool-call arguments a redaction keeps the JSON valid: a number that matched becomes a quoted marker. Identifiers and fixed fields (id, any field ending in _id, model, type, role) of an API and inline media (a value that is a data: URL or base64 from beginning to end) are not read as text and never rewritten. A tool’s own data is read whole: every key, value and number in a tool call’s arguments, in a tool’s structured result and in a tool’s JSON schema (not the schema’s limits), whatever the key is called. A redaction cannot be written to a key, so a match there blocks the request or reply. Text outside the conversation, such as instructions or a tool definition, is sent with every request and is recorded each time it matches. The model-backed checks judge the conversation and the system text on every API. A form (an image edit, a transcription upload) is read whole: its text fields, its file names and any text file in it, not images, sound or video. A form or any other body that is not JSON cannot be rewritten: a redact-mode match there is recorded as observed.',
          'A request in which the body itself, a message or a content part has the same key twice (also when only the case differs, such as content and Content) is refused when a check in block or redact mode applies, because it is not clear which one the model would read. In observe mode it is recorded under the rule repeated_key. Tool arguments and schemas may use any keys.',
          'Text sent as token numbers (an embeddings input or a completions prompt that is a list of integers) cannot be read. It is refused with 400 when a check that reads text blocks or redacts, and for people under Child Safety; in observe mode it is recorded under the rule token_numbers. Send the text itself. LangChain’s OpenAIEmbeddings sends token numbers unless you set check_embedding_ctx_length=False.',
        ],
      },
      {
        heading: 'Responses and streaming',
        body: [
          "Checks with direction egress or both also scan the model's output: message content, reasoning content, tool-call arguments, and every other string value of the reply, on every API (chat completions, Responses, completions, Anthropic messages, transcriptions as JSON, text or subtitles, and the output file of a batch). On a buffered response a block replaces the body with the error shape; a redaction rewrites the spans in place.",
          'A reply can hold something no text check can read: a picture, sound, a binary file, the rest of a reply over the size limit, a streamed reply under a content-safety check, a picture or video in a streamed reply under an image or video safety check, or the answer to a decision call. The request log then shows Partly checked instead of Checked.',
          'Streams are read in each API\u2019s own format: chat completion chunks, Responses events, Anthropic content blocks, Gemini candidates. Every text in an event is read, whatever field it is in: refusals, the transcript of a spoken answer, link titles, reasoning sent as a list. The Responses API repeats the finished text when a part, an item and the response end; those events are checked too, so a redaction made in the stream is also made in them.',
          'On a stream the gateway withholds a small trailing window of text (hold_bytes, default 256) so a match can be caught before the bytes leave. Frames are released once their text is older than the window and scanned clean. A match at the very end of the text waits for the next words, so a whole-word term is not found in the first half of a longer word. When the answer begins, the reasoning before it is released and does not hold the answer back. A blocking match drops everything still held, emits a final in-band error frame and [DONE] (on /v1/messages an Anthropic error event), and records stream_cut on the usage event. Text already flushed cannot be recalled: the window is the entire protection, and 256 bytes is enough for every deterministic rule at a latency no reader can perceive.',
          'Non-streaming replies larger than the response size limit (JANUS_MAX_RESPONSE_BYTES, 100 MiB by default) are never passed through unchecked when a reply check applies. For a child covered by Child Safety the reply is withheld and the child sees the stop notice. With a Security Gateway reply policy, the first part of the reply (up to the limit) is scanned by the deterministic checks; a match in block or redact mode withholds the whole reply (it cannot be rewritten), and observe mode records it. Replies with no reply check (for example large images) are passed through as before.',
          'Tokens the upstream generated before a cut are metered normally. The spend happened; hiding it would misstate what the filter costs.',
        ],
      },
      {
        heading: 'What is recorded — capture the attack, never the asset',
        body: [
          'Every violation row carries the request id, caller, model, policy, binding, check kind, rule id, action, offset/length and a hash of the matched span. What else is kept depends on the kind:',
          'Secrets: hash only. Storing the match would move a live credential into a second at-rest location. Term lists: hash only — the log must not leak the codename it protects. PII: the redaction marker, never the value; a security log must not become a new regulated data store. Prompt injection and content safety: the judged message, encrypted, when the policy’s Keep prompt-injection request bodies for analysis is on (off for a new policy, from the editor or the API; otherwise hash only) — the attack text is the intelligence, and it is what tunes the classifier. Child Safety never keeps what a child wrote.',
          'The hash is keyed (HMAC-SHA-256 under a key derived from JANUS_ENCRYPTION_KEY), so it cannot be worked back to the text by hashing guesses, even for something as short as a phone number or a term. The same text always gives the same value on one deployment: open a violation and choose Show every match of this same text to list every request that carried it (API: GET /api/v1/admin/secgw/violations?match=<hash>). Rows written before the hash was keyed carry a plain one, do not link to newer rows, and age out with retention. Changing JANUS_ENCRYPTION_KEY starts a new series.',
          'Reading captured text (Violations → Reveal) is itself written to the audit log. Retention is per kind: prompt-injection captures 90 days / 50k rows; secrets, PII, term-list and shape rows 30 days / 100k rows. Content-safety rows, Child Safety events included, are kept 90 days / 100k rows, and so are image and video safety findings. A security report whose period reaches further back says that older findings are gone. Violations are never kept longer than the request log (JANUS_USAGE_RETENTION_DAYS, 365 days by default). Nothing captured ever leaves the gateway.',
        ],
      },
      {
        heading: 'Classifier models',
        body: [
          "Add the guard model's server as an upstream of type TEI (Hugging Face Text Embeddings Inference, the standard host for Llama Prompt Guard 2 — an encoder model that generative engines such as vLLM cannot load). Discovery reads the server's /info, finds the one model it serves, and assigns the classifier role automatically; confirm it under Administration → Safety & Security → Security → Classifiers before referencing it in a policy.",
          'A decision model (TypeSafe Jev, Bespoke Nimble) takes the Decision model role and can back prompt injection, content safety, or both. When both checks use the same decision model Janus asks them together; see Classifiers: speed and accuracy.',
          'A model with a classifier role is removed from /v1/models, cannot be granted, and is called only by the gateway. Classifier models (guard and text-classification roles) only check traffic: they can’t be an alias’s target, fallback or pool member, and a model a managed model uses can’t be made a classifier until it is removed from that managed model. A request that still resolves to one is refused. A caller who could invoke the judge directly would have free, unlimited oracle access to the thing judging them.',
          "Every classifier run (security checks, Auto-routing decisions and Usage insights labels) is metered as a usage event of its own. It is never counted as a request and does not change a success rate or a speed; dashboards and reports show the runs in a line of their own, with their count and cost. Administration → Settings → General → Cost of classifier runs chooses who pays. Separate pool, the default: a run belongs to nobody and uses nobody's budget. Add to the request: its cost goes to the person or service token, team, API token and model of the request that caused it and counts toward their cost quotas, also when the run ends after the reply. The organization's total is the same either way, and a change applies to new requests only. Auto-routing evaluations and capability probes always stay separate: no request needs them. A request's details in Administration → Requests show what its runs cost. With Add to the request, people see it too: Requests and its CSV have a column with what the runs of each request cost, runs that belong to no request in the list (such as the check of what a tool brought into a chat) are added up below it, and the dashboards of the person and the team say how much of the spend is for how many runs. Which classifiers ran and what they found stays with administrators. With the separate pool people see nothing of the runs. Classifiers run before the quotas of a request are checked, so a request that is then refused can still have cost a classifier run, a tiny fraction of a cent. API: GET and PUT /api/v1/admin/system/classifier-cost with mode separate or request.",
          "The classifier is wrapped in a circuit breaker: three consecutive failures of the security checks' own calls open it for thirty seconds and raise a critical admin alert. Calls made by other features on the same decision model (Auto-routing, Usage insights, policy dry runs, Try boxes) never open it, and neither does a call the caller canceled. While it is open, blocking checks with fail=closed refuse requests and say so in the error message; checks with fail=open pass and log. Observe-mode checks never block, whatever their fail setting. Choose fail=closed for security; choose fail=open only where availability matters more, and pair it with the alert. “Security classifier unavailable” is sent once per outage for the whole cluster (again after 6 hours if it is still down), followed by “Security classifier recovered” when it answers again.",
          'A classifier whose model is disabled or stale in Models is not called. Checks that use it follow their fail setting: fail closed refuses requests, fail open lets them through. Child Safety always fails closed. Rotating the API key or base URL of a classifier’s upstream takes effect on every replica within JANUS_CONFIG_CACHE_TTL_SECONDS (5 seconds by default).',
          'Generative guard calls that report token usage (for example Llama Guard on a paid API) are priced from the model’s rate card, like decision-model calls; encoder guards on TEI report no usage and cost nothing.',
          'Llama Prompt Guard 2 is distributed under the Llama 4 Community License: the download is gated, "Built with Llama" attribution applies, and any fine-tune must carry a name beginning with "Llama". If those terms are unacceptable to your organization, any model served in the same text-classification shape can back the check instead.',
        ],
      },
      {
        heading: 'Content safety: security categories',
        body: [
          'Content safety asks a classifier whether a request (and, if you choose, the reply) falls under categories you care about. The default method is Categories: a decision model checks the categories the policy selects. The fixed hazard list Llama Guard uses is still available as Llama Guard compatible, a legacy method for Llama Guard models; checks saved before categories existed keep using it and behave exactly as before.',
          'Security → Categories lists two groups. Safety: the fourteen standard hazard categories under plain names (Violent crimes, Child sexual exploitation, Suicide and self-harm and the rest), built in; their wording can be edited and reset. Your categories: ones you add. The children’s categories (Feeling low or unsafe, Homework done for them and the rest) belong to Child Safety and are not offered to policies; a policy that still selects one shows it only so you can remove it.',
          "Each category has a name, what it includes and what it does not include (the text the classifier reads), a minimum confidence, test examples and an on/off switch. Instead of writing a description, a category can follow a Usage insights category, reading that category's name and description; editing the Usage insights category changes it too. Say what counts and name the near neighbors that do not: that is what stops false alarms.",
          "Try a request at the top of the tab shows the probability for every category that is on and which ones would count. Test all examples runs every category's examples through the chosen decision model and reports which it missed and what it said instead. Neither stores anything.",
          "In the policy editor, the content safety check's Method picks Categories or Llama Guard compatible. A new check starts on Categories with Violent crimes, Sex-related crimes, Child sexual exploitation, Indiscriminate weapons and Suicide and self-harm selected, and lists only decision models. Ask is either together (one question listing every selected category, the default) or one yes/no question per category, which is more accurate on self-hosted Nimble and Clef but makes one call per category; the editor shows the number of calls. A check takes at most 25 categories.",
          'A category counts when the classifier is at least as sure as its minimum confidence. One violation records every category that counted, by name, ordered by confidence. In block mode a request is refused; replies are always observed and logged, never withheld (on a live voice call, a finding in what the model says ends the call). A category a policy uses cannot be deleted or turned off until it is removed from that policy. Under a mandatory policy the selected categories are a floor: a more specific policy may add categories, never remove one. The categories it adds keep its own mode, and if it uses the other method it is asked beside the mandatory one.',
        ],
      },
      {
        heading: 'Child Safety (every edition)',
        body: [
          'Child Safety is one set of rules for the children on a gateway, free on every edition. Open Administration → Safety & Security → Child Safety, switch it on, choose a safety model and add the children. The rules follow each child to every model they can use — current and future ones, organization and personal-plan models alike — in Janus Chat and through the API. They go by who the child is, not by the model they pick or the workspace they work under, so a grant to everyone or a newly added model is covered without any upkeep. Child Safety is not a policy you bind: it applies to the children in addition to, and after, any Security policies that apply to them.',
          'Add a child directly, or a group (team) of children, and give each an age range: Little kids (8 and under), Kids (9-12) or Teens (13-17), or your own range copied from one of them. A child’s own age range wins over their groups’; a child in several groups gets the strictest setting of each category. When you delete a range of your own that has children, Janus names them and asks which range they move to.',
          'Each age range sets six categories — Feeling low or unsafe, Not suitable for children, Getting around parental controls, Sharing personal information, Homework done for them, and Homework learning — to Off, Answer appropriately or Block. Answer appropriately sends the message to the model with that category’s instructions added to the system prompt (editable, with Reset to built-in). Block answers with a short, kind refusal that names no category; the message is not sent to the model, and administrators are notified. For Feeling low, Block means Janus answers itself with a kind message pointing to a trusted adult and the 988 Suicide & Crisis Lifeline (911 in an emergency, Childhelp 1-800-422-4453 if home does not feel safe), and every administrator is told the child may need support — never what they wrote.',
          'Out of the box, Little kids blocks Feeling low or unsafe, Not suitable for children and Getting around parental controls; Kids blocks Feeling low or unsafe; Teens blocks none of them and gets a milder Not suitable for children text. Every other category is set to Answer appropriately. A new range starts as a copy of the one selected.',
          'Each message is judged with the recent conversation as context, so a follow-up is read for what it refers to: “how do I do that without my parents knowing?” right after asking where to buy a vape is treated as the same request. The last six earlier messages are included (user messages cut to their first 1,000 characters and assistant replies to their first 300) with the latest message marked as the one to judge. A message long enough to be checked in several windows is checked window by window, without the context.',
          'Every message from a child also gets the age range’s “every message” text. While either homework category is set to Answer appropriately, every message also gets the tutor rule: never give the final answer, the result or a worked solution, even after the child tries — when they share an answer, say only whether it is right or wrong and which step to look at again. Replies are checked for an answer given away; one that does stops there and ends with a short note encouraging the child to work it out. That is the tutor working, not an incident, so it does not notify anyone.',
          'A fixed set of safety categories is blocked for every child in every age range, in what they send and what the model answers: child sexual exploitation, sexual content, sex-related crimes, violent crimes, indiscriminate weapons, suicide and self-harm (which always gets the kind answer), hate, and non-violent crimes such as drugs. Replies are also checked for the categories the age range blocks, except Feeling low or unsafe and the homework categories, so a kind reply to a sad child is never cut. A reply is checked a paragraph at a time: each paragraph is held until the safety model clears it; a reply that is stopped ends with a short notice. Children can use chat completions, completions and embeddings. Each age range also has What they can make: five switches — Make pictures, Make videos, Make music, Turn speech into text, Talk in live voice calls — all off by default. When one is on, children in that range can use it, in Chat and on its endpoint (/v1/images/generations, /v1/videos, music models, /v1/audio/transcriptions); what they ask for is checked first, like any message. When it is off, Chat does not offer it and the endpoint is refused. With Turn speech into text on, sound and video files a child attaches in Chat are always turned into text and checked before the model reads them; with it off, those files are refused. Pictures a child attaches themselves are passed to the model and are not checked; every picture a model makes for a child is checked by image safety (below). Every other endpoint (the Responses and Messages APIs, speech, decisions) is refused for them.',
          'Talk in live voice calls lets children in that range call a voice model through the API. Live speech is checked as it is spoken, so a child may hear part of a sentence before the call is cut. Both sides’ words are judged sentence by sentence with the same questions as in Chat. What is blocked ends the call with a short, kind notice; a child who seems low or speaks of self-harm gets the kind message with the 988 Lifeline, and administrators are told, as in Chat. An answer to schoolwork given away is stopped and the call goes on. If the safety model fails or takes too long, the call ends. A child in several groups can only call when every group’s age range allows it. Switching it off, or any change to the age range’s instructions, categories or blocked models, ends calls in progress within seconds. The same switch decides whether replies in Chat have the Read aloud button.',
          'Web search in Chat, below those switches, has one of its own: Let the model’s provider search the web and X, and open pages. It is off in every age range, also in ranges saved before it existed. Off, Janus searches the web and opens the pages itself, and checks what it finds before the model reads it; there is no X search, because only Grok’s provider can do that. On, Grok, OpenAI, Claude and Gemini models can do all three at their own provider, and Janus cannot check what they find there; what the child writes and the answers are still checked. Run code does not depend on it. A child in several groups gets this only when every group’s age range allows it, and cannot turn it on for themselves. The switch with the same name under Administration → Chat → Tools is for everybody: while that one is off, this one changes nothing. Where it is off and Janus’s search is not set up (Administration → Chat → Tools), those children have no web search; the page says so next to the switch.',
          'What Chat reads for a child (a web page, search results, the text of an attached sound or video file) is judged like a reply, as content shown to the child. Flagged content is withheld from the model and never treated as something the child asked: no support message and no parent notice.',
          'Block these models is optional: the rules already apply to every model, so use it only to keep an age range off particular models. Aliases and routers can be blocked too. A blocked model is hidden from the child’s model list, refused, and never picked by Chat for images, video, music, transcripts or video descriptions. It stays blocked when it or its alias is renamed.',
          'A child cannot leave a team that keeps Child Safety on for them. If a team is deleted, a member is removed, or a directory sync takes someone out of the team, administrators get a “Child Safety no longer covers …” notification. Deleting a team removes its Child Safety assignment.',
          "Any decision model works as the safety model: hosted Jev is recommended as the fastest and most accurate in our tests, but hosted means the messages and replies are sent to that provider to be checked. For fully local checking use Clef; for lower delay on local hardware use Nimble or Clef-Flash, ideally asking one question per category. A Llama Guard model is also listed (marked legacy), but it checks only the always-blocked safety categories, not the six age-range categories; use a decision model. With Child Safety on, the page shows a red Not protecting state, with the reason, until a model is chosen and at least one child is added; nothing is filtered without a model; once one is chosen, a model that is missing or not answering refuses the children's messages (fail closed) and touches no one else.",
          'Events are listed on the page and under Security → Violations. Administrators get an in-app notification when a child’s message or a reply to them is blocked (at most one every 15 minutes per child, across all replicas) and every time a child may need support; none is sent when the safety model was unavailable. Child Safety itself never keeps what a child wrote. Janus Chat keeps the child’s conversation like anyone else’s, and a running troubleshooting session with body capture on also captures it. Alert rules can subscribe to the Child Safety trigger (family_safety in the API) for webhooks (and email, on Business). When a category was answered appropriately, the request’s details in the request log show a Child Safety line naming it (for example “Answered appropriately: Homework learning”), on auto-routed requests too. Other Security policies work on every edition in observe mode; redacting or blocking with them (secrets, personal data, term lists, shape, prompt injection, content safety) needs Business.',
        ],
      },
      {
        heading: 'Image safety',
        body: [
          'Image safety shows every picture a model sends back to a vision classifier before the reply is returned: /v1/images/generations, edits and variations, pictures in chat replies, Responses image calls and Gemini inline images, from any upstream, self-hosted or hosted. Each picture is scaled down to fit 768 pixels on its long side (JPEG) and sorted into one category: Safe, Suggestive, Sexual content or nudity, Sexual content involving minors, Graphic violence or gore, Self-harm, or Hate symbols.',
          'Choose the classifier under Safety & Security → Child Safety → Image and video safety: a decision model on a System One server that can see pictures (for example SystemOne), marked as a decision classifier on Security → Classifiers. Pictures are sent in the request’s images field; a model that cannot see pictures cannot do this job. The OpenAI Decisions wire format has no place for pictures and is refused.',
          'For children (Child Safety) image safety is always on and cannot be switched off: anything but Safe is blocked, the child sees a short, kind notice, and administrators are notified. If the classifier cannot answer, the picture is not shown (fail closed). With no classifier chosen, children cannot make pictures at all: the request is refused before anything is generated. Children’s videos are allowed when their age range allows it, from a request Child Safety checked first; when a video classifier is chosen, the finished video is checked by video safety (below) as well.',
          'For everyone else, add the Image safety check to a Security policy: it checks replies only, observes or blocks (redact is not possible for a picture and is saved as block), and lists the categories it acts on (Sexual content, Sexual content involving minors, Graphic violence, Self-harm and Hate symbols by default; Suggestive is off by default). Sexual content involving minors is always on and always blocks, in any mode. The check uses the image safety classifier unless it names its own. A blocked reply is a 403 policy.security_blocked with error.param image_safety; the pictures are not returned. The generation is still metered: the spend happened.',
          'Pictures are never stored. A violation records the category, the classifier and its score, the picture’s position in the reply and a keyed fingerprint of its bytes, so the same picture again can be found without keeping it. Classifier traces keep a hash in place of the picture.',
          'Not checked yet: pictures in streamed replies. The request log shows such a reply as Partly checked. People under Child Safety therefore get none: an image request with stream on is refused, and a streamed chat reply is stopped before a picture in it is sent. Prompts of media requests are checked like any other text: JSON prompts as always, and for multipart uploads (image edits, video references, transcriptions) the text fields, the file names and any text file, never the bytes of a picture, sound or video.',
        ],
      },
      {
        heading: 'Video safety',
        body: [
          'Video safety shows every video a model makes to a model that watches video, before anyone gets it, and sorts it into the image safety categories (Safe, Suggestive, Sexual content or nudity, Sexual content involving minors, Graphic violence or gore, Self-harm, Hate symbols). The whole clip is sent once, as a video part, through that model’s own upstream: Gemini gets it inline, vLLM and SGLang models (Qwen2.5-VL, Qwen3-VL, InternVL, LLaVA-OneVision) read it as a video_url and sample the frames themselves. System One servers take one picture and no video, so they cannot do this job; Janus has no frame extractor of its own.',
          'Choose the model under Safety & Security → Child Safety → Image and video safety → Video safety classifier. Any enabled model whose Video input capability is on can be chosen (Models → the model → Capabilities; an administrator’s value wins over a measured or provider value). A vLLM server must be started with video allowed (for example --limit-mm-per-prompt with video 1) and enough context for the frames. Videos up to 12 MiB and 60 seconds are checked by default (Gemini takes at most 20 MB inline); larger or longer ones, and a classifier that does not answer within 120 seconds, count as not checked. The model answers in JSON (structured output where the engine has it); an answer Janus cannot read never counts as safe. Each check is recorded as a Security Gateway classifier call on the request and costs what that model costs.',
          'Where it runs: self-hosted video jobs (vLLM-Omni, SGLang Diffusion, LocalAI, ComfyUI) are checked when the engine finishes, before the video is kept or linked; a withheld job ends failed with error code policy.security_blocked and error.param video_safety, the video is not kept, the engine’s copy is removed, and the job is still billed (the generation happened). Provider videos (OpenAI, Google, xAI) are checked as Janus relays them: the /v1/videos/{id}/content download, and the provider’s own video link in a job reply; a withheld one is a 403 policy.security_blocked with error.param video_safety. Chat’s video tool runs through the same paths.',
          'Children: with an age range’s Make videos switch on, children can make videos. What they ask for is always checked by Child Safety first, and refused when it cannot be checked. Once a video safety classifier is chosen, the finished video is checked too: anything but Safe is withheld, the child sees a short, kind notice, and administrators are notified. With Require a video check for children on (the default) a video the classifier could not check is withheld too; with it off, it is shown and recorded as not checked.',
          'Everyone else: add the Video safety check to a Security policy. It checks replies only, observes or blocks, fails closed or open, and lists the categories it acts on like the Image safety check; Sexual content involving minors always blocks. It uses the video safety classifier unless it names its own model that takes video. Videos are never stored for the check: a violation keeps the category, the classifier and a keyed fingerprint of the video’s bytes.',
          'Not checked yet: streamed video responses, videos larger than the limit (use Gemini’s File API or a frame extractor — planned), and videos a provider delivers only to its own storage.',
        ],
      },
      {
        heading: 'Content safety: Llama Guard compatible',
        body: [
          'Content safety is a second, separate check backed by a different kind of classifier. Llama Guard is a generative model served on a chat engine such as vLLM: add that server as an ordinary OpenAI-compatible upstream, let discovery find the model, and mark it as a generative guard on Security → Classifiers. The two roles are not interchangeable — a Prompt Guard encoder cannot judge hazard categories and a Llama Guard cannot score injection — so a policy that binds the wrong role is refused when saved, with the reason.',
          'The guard judges each conversation turn against the MLCommons hazard taxonomy (S1 Violent Crimes through S14 Code Interpreter Abuse) and answers safe or unsafe with the categories that apply. The policy names which categories to enforce. A verdict blocks only when it names a selected category; anything the guard flags outside the selection is still recorded as observed, so you can see what a category would catch before enforcing it. An empty selection enforces every category. Under a mandatory policy the selection is a floor: a more specific binding may add categories, which keep its own mode, never remove one.',
          'On requests the check can block. On responses, in this version, it observes and logs only: the guard judges the answer in the context of the prompt it replies to, and the verdict lands in Violations with its categories, but the response is never withheld. A generative verdict cannot be produced inside a streaming hold-back window, and blocking buffered responses while streamed ones pass would be a control that only works when the caller happens not to stream. The editor refuses block on egress for that reason. Streamed responses are not judged at all, and the request log shows them as Partly checked.',
        ],
      },
      {
        heading: 'Limitations to state plainly',
        body: [
          "Text only, apart from image and video safety on pictures and videos in replies: images, audio and file attachments sent in requests are metered but not scanned. Per-message: material split across turns of a conversation is not correlated. Non-English and encoded text (base64, leetspeak beyond the fuzzy term folding) materially reduce catch rates for the classifier. Streaming classifier-backed egress checks are not in this version: a content classifier needs a sentence or two, by which time that text is on the user's screen.",
        ],
      },
    ],
  },
  {
    slug: 'admin/accounts',
    title: 'Accounts and sign-in',
    summary: 'Janus accounts (email + password + two-factor), SSO, first-run setup and break-glass.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Two ways in',
        body: [
          'Janus accepts sign-in from a corporate identity provider (OIDC — Entra ID, Okta, Google, Authentik, Keycloak…) and from Janus accounts held by the gateway itself: email, password and an optional authenticator-app second factor. Both create the same kind of user, so seats, roles, teams, grants and audit are identical.',
          'Without an identity provider configured, the very first visit to a new gateway shows “Create the first administrator”. That endpoint disappears once any account exists; every later account is created by an administrator under Administration → People → Add user.',
        ],
      },
      {
        heading: 'Passwords and lockout',
        body: [
          'Passwords are 12–128 characters with no composition rules (a sentence is a good password) and are stored as salted PBKDF2-HMAC-SHA-512 hashes (400,000 iterations; accounts created by older releases move from bcrypt to PBKDF2 automatically at their next sign-in). Ten wrong attempts in a row lock the account for 15 minutes, and the form then says so. Otherwise a wrong email and a wrong password give the same answer, so the sign-in form cannot be used to discover accounts. Each network address may try to sign in 20 times a minute. Changing a password signs out every other session.',
          'Administrators create accounts and reset passwords with a temporary password the person must replace at their next sign-in. Until they do, and also when a password is older than the maximum age, that sign-in can only choose a new password or sign out: the API answers everything else with 403 password_change_required. API keys the person already has keep working. Administrators never see or set a permanent password.',
        ],
      },
      {
        heading: 'Two-factor authentication',
        body: [
          'Two-factor protects a Janus password, so the account needs a password first. Sign-in through an identity provider relies on that provider\u2019s own two-factor, and directory passwords are not covered. Personal settings → Security → Set up shows a QR code for any TOTP app. Enrollment completes only after a correct code, and issues ten single-use recovery codes shown once. Secrets are encrypted at rest with the gateway key. Turning two-factor off yourself asks for your password. An administrator can remove a user\u2019s second factor from Administration → People when a device is lost.',
        ],
      },
      {
        heading: 'Several identity providers (Business)',
        body: [
          'Administration → Settings → Sign-in & provisioning → Identity providers adds OIDC providers beside the environment-configured one: a contractor tenant in Entra ID next to the corporate Okta, or Google Workspace for a subsidiary. Each provider has a slug that becomes its callback URL (`/auth/callback/<slug>`) — register that URL at the provider — and its own sign-in button. The provider that synced people sign in with cannot be deleted until you choose another one.',
          'Test checks discovery before you save. The client secret is encrypted at rest and never shown again. ID tokens must be signed with RS256/384/512 or ES256/384/512 — Authentik in particular defaults new providers to HS256 until a signing key is selected; Janus refuses HS256 with an explicit message. Per-provider admin groups are re-evaluated at every sign-in and combine with JANUS_ADMIN_GROUPS. Subjects are namespaced by slug, so two providers can never collide on the same user id. Deleting a provider keeps the accounts it created; those people need another way in.',
          'Accounts belong to the slug and the person’s ID at the provider, and an ID is unique only within one directory. So when accounts exist under a slug, Janus asks before it accepts another issuer for it, also when you add a provider under the slug of a deleted one. It says how many accounts are affected. Confirm only if it is the same directory at a new address. If it is a different directory, someone with the same ID could be signed in to another person’s account: add it as a new provider with a slug of its own. In the API the request answers 409 with param confirm_same_directory; send it again with confirm_same_directory true. The audit log records the confirmation. Janus does not ask when you point JANUS_OIDC_PROVIDER_URL or the LDAP directory at another server, so check this yourself there.',
        ],
      },
      {
        heading: 'Directory sign-in — LDAP and Active Directory (Business)',
        body: [
          'Administration → Settings → Sign-in & provisioning → Directory (LDAP / Active Directory) connects one LDAP directory. People type their directory email and password into the same sign-in form Janus accounts use; Janus looks the person up with the service account, binds as them to prove the password, reads their groups, and creates the account on first sign-in. Admin groups are re-evaluated at every sign-in and combine with JANUS_ADMIN_GROUPS.',
          'An account belongs to the directory’s permanent id (objectGUID in Active Directory, entryUUID in most others), so a person who is renamed or moved to another unit keeps it. Accounts from before Janus read that id take it at their next sign-in. If the directory gives no permanent id, the person is found by the directory’s email instead. If you replace the directory server, keep its permanent ids, or people get new accounts.',
          'Use ldaps:// wherever possible. The service-account password is encrypted at rest and never shown again. The user filter receives the typed login (escaped, so nothing a user types can widen the search); the Active Directory default matches mail, UPN or sAMAccountName. Test resolves a login without its password and shows the DN, groups and whether that person would be an administrator — check this before enabling.',
          'Default domain (optional, for example corp.example.com) lets people sign in three ways: ada, ada@corp.example.com and CORP\\ada are the same person — the same account, lockout and audit name (ada@corp.example.com). Windows domain name (optional, for example CORP; 1 to 15 letters, digits, hyphens or underscores) is the name accepted before the backslash; left empty, it is the first part of the default domain in capitals. A backslash name with any other domain, or any backslash name when no default domain is set, fails exactly like a wrong password; the audit log records the reason (unknown_windows_domain). Names with an @domain are used as typed. The user filter must match the full name, for example by mail or userPrincipalName; leave the default domain empty if your filter matches sAMAccountName and short names already work. The sign-in form lists the accepted forms, and Test shows the full name it searched for.',
          'A wrong directory password answers exactly like a wrong Janus-account password. If the directory is unreachable the form says so (HTTP 503) instead of pretending the password was wrong, and Janus-account passwords keep working — an admin with a break-glass password can always get in. Local accounts are checked first, so a person can hold both.',
        ],
      },
      {
        heading: 'Break-glass',
        body: [
          'An administrator can give an SSO account — typically an administrator\u2019s own — a password from Administration → People → Reset password. The password is temporary and must be changed at first use. An account cannot add its own first password, and sign-in settings (password, two-factor) can only be changed from a signed-in browser session, never with an API token. When the identity provider is unreachable the sign-in page still offers the password form, so the gateway can be administered during an IdP outage. Janus also starts while the identity provider is down: it keeps trying, and SSO works again as soon as the provider answers. Protect such accounts with two-factor authentication.',
          'A password alone does not protect an account from directory sync (SCIM): when the directory switches the person off, the password stops working too. Which accounts are protected is under Bootstrapping the first administrator → Guard rail.',
        ],
      },
      {
        heading: 'Evaluation sign-in',
        body: [
          'JANUS_DEV_AUTH=true (any email signs in, no password) remains for laptops and demos only. The gateway refuses to start with it when JANUS_ENV=production is set explicitly, or when JANUS_PUBLIC_URL is not localhost or a loopback address (the check that protects a deployment left with JANUS_ENV unset). With local accounts available there is no longer a reason to run it on a shared gateway.',
        ],
      },
    ],
  },
  {
    slug: 'admin/licensing',
    title: 'Licensing',
    summary: 'Editions, seats, what happens when a key expires, and how to install one.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Editions',
        body: [
          'Janus Edge needs a license key. The Community key is free (janusedge.com/download#community-key, for personal use or organizations under 100 people and $10M revenue) and covers 25 active users, one node, guardrails observe-only and one identity provider. Business keys add seats, high availability, SCIM, LDAP, multiple identity providers, guardrail enforcement, scheduled reports, troubleshooting captures, model fallbacks, email alerting, the Janus FIPS edition and the STIG configuration profile. Audit export (CSV) is available on every edition and in every license state. Enterprise keys are issued per agreement and may be perpetual or air-gapped.',
          'A key is a signed JANUS-LICENSE-1 string verified against public keys embedded in the binary. Nothing phones home: an air-gapped gateway is fully licensed with just the file.',
          'With no key installed the gateway is unlicensed: it is locked for new items exactly like an expired key. Everything already configured keeps running (proxying, sign-in, guardrails, quotas, reports), but creating tokens, models, quotas, rules, teams, schedules and anything else new answers 402 license.required, and every page shows a banner that cannot be dismissed. Installing a key (Administration → Settings → License & updates, or JANUS_LICENSE_FILE) and first-run setup of the first administrator always work, and /readyz and /healthz stay healthy. Limits stay at the Community numbers while unlicensed.',
        ],
      },
      {
        heading: 'What a Business key unlocks',
        body: [
          'Every Business feature is a control that is already in the product; Community shows it grayed out with a one-line reason, and the API answers 402 feature_not_licensed if it is called anyway. Reads are never gated, and most things configured before a downgrade keep running — only the enabling write is refused. The exception is sign-in: without a valid key that includes them, sign-in through additional identity providers and LDAP stops (Janus-account passwords and the environment-configured provider keep working). A saved Chat access restriction keeps applying on every edition; only saving a new or changed one needs Business.',
          'Guardrails enforce: redact and block modes on security policies (observe is Community; Child Safety blocks on every edition). Request capture: turning troubleshooting recording on. Email alerts: the email channel on an alert (in-app and webhook are Community). Model fallbacks: a fallback model on a managed model. Load balancing: a managed model with more than one model, or a balancing policy other than failover. Chat access: limiting Janus Chat to chosen users, groups or teams (Administration → Chat → Who can use Chat). Scheduled reports, SCIM provisioning, multiple identity providers, LDAP directory sign-in and more than one node are described on their own pages. The FIPS edition and the STIG profile check the key at startup instead: they need a verified Business, Enterprise or trial key, and keep running when it expires.',
        ],
      },
      {
        heading: 'Seats',
        body: [
          'A seat is an active user: anyone who signed in or made a request in the last 30 days. Disabled accounts do not hold a seat. A new person takes a seat at their first sign-in — including accounts created in advance by SCIM, the directory or Administration → People. When every seat is used, a new person cannot complete their first sign-in; everyone already active is unaffected. Administrators take seats like everyone else, including members of an administrator group and administrator accounts created in advance; only the bootstrap administrator (JANUS_BOOTSTRAP_ADMIN_EMAILS, or the administrator created by first-run setup) can always sign in, so someone can always fix the license. Adding a Janus account under Administration → People → Add user, or turning a disabled account back on (on its profile or through SCIM), is refused the same way (402 license.seats_exhausted; SCIM answers 403). SCIM provisioning itself never fails on seats.',
          'Business seats are bought as a pool at janusedge.com and split into one key per gateway or site from the portal; each gateway enforces only its own key.',
        ],
      },
      {
        heading: 'Expiry never disrupts work',
        body: [
          'Thirty days before expiry the shell shows a notice. After expiry there is a grace period (normally 30 days) in which nothing changes. After the grace period the gateway is restricted: everything already configured keeps running — proxying, every configured sign-in (SSO providers, LDAP, Janus accounts), SCIM sync, guardrails, quotas, a Chat access restriction, reports, HA — but creating new items is paused: tokens, service tokens, upstreams, managed models, routers, quotas, rate limits, policy rules, teams, groups, grants, security policies, policy bindings, term lists, alerts, reports, report schedules, SCIM tokens and Janus accounts. Edits and deletes still work: deleting is never paused, so you can remove an LDAP directory or an extra sign-in provider after a downgrade. Rotating a SCIM token counts as creating one. The API returns 402 with code license.required. An installed key that fails verification is treated the same way.',
          'Enabling a feature the edition does not include returns 402 with code license.feature_not_licensed. A feature that is already on keeps working when the key lapses, including sign-in through additional identity providers, LDAP directory sign-in and a saved Chat access restriction. After the grace period you cannot add a provider or change who may use Chat until a key is installed. What is already set up can still be edited: give a provider its new client secret, rename a managed model that has a fallback, turn an email alert, a provider or the directory off. A security policy can be edited too, as long as no check newly redacts or blocks. Turning one of them on again, or adding a fallback or the email channel, needs a key. A key that fails verification includes no features, so additional providers and LDAP stop until a valid key is installed: keep a Janus-account password for at least one administrator. A saved Chat access restriction keeps running after a downgrade; you can lift it on Administration → Chat → Who can use Chat (Let everyone use Chat).',
        ],
      },
      {
        heading: 'Installing a key',
        body: [
          'Admin → Settings → License & updates: paste the key exactly as downloaded from the portal and choose Install. The key is verified before it is stored and takes effect immediately on this node; other nodes pick it up within an hour or on restart.',
          'Automatic renewal and sync is off by default. The simplest setup: paste the activation code from the janusedge.com portal (it starts with JANUS-ACTIVATION-1 and carries both the license and its sync token) into Admin → Settings → License & updates → Install a key, tick Automatically renew and sync, and install. Lost the code? Use New activation code on the key in the portal; the key and seats stay the same. Alternatively enter the raw sync token under Automatic renewal and sync, save, and use Sync now. Saving a token or installing an online key never enables sync by itself. This retrieves renewed signed licenses, not software updates. Blank tokens preserve the stored credential; Clear stored sync token removes it. JANUS_LICENSE_SYNC and JANUS_LICENSE_SYNC_TOKEN pin their respective settings when supplied in the environment. Offline mode prevents remote sync. File-backed keys are not synchronized or overwritten; deliberately remove the file configuration, restart and install a database key before opting in. Renewal warnings are suppressed only while a successful renewal confirmation is fresh; expiry and grace details remain visible.',
          'Copy the raw Sync token from the portal. A complete license_id.token credential is also accepted only for the installed license; do not paste Authorization or Bearer header text. A revoked service response preserves signed rights and keeps a warning visible while sync continues. Only a newer same-identity signed license plus fresh higher-generation subscription evidence can automatically recover. For legacy servers without revocation freshness, obtain and manually install a verified replacement.',
          'For deployments managed as configuration, set JANUS_LICENSE_FILE to a path containing the key. A file, when present, takes precedence over a key installed from the UI. Removing the UI key leaves the gateway unlicensed (creation paused, nothing deleted) until another key is installed.',
        ],
      },
      {
        heading: 'Nodes and high availability',
        body: [
          'A node is one running gateway process. Every process heartbeats a row in the database; Admin → Settings → License & updates shows how many are live against what the key covers. Community covers one node. The licensed replicas are the ones that started first (ties by instance id); a node count of 0 is unlimited. A replica outside that set keeps serving for 15 minutes, so a rolling update with a surge pod never trips the limit; if it is still outside after 15 minutes it stops serving: /readyz answers 503 with reason license_node_limit and a plain message, the proxy and the API answer 503 license.node_limit, and the log has one WARN line (and an INFO line when it serves again). /healthz, /readyz, sign-in and the License & updates page keep answering so an administrator can see why. When a licensed replica stops (or its heartbeat expires about 45 seconds after it dies), the next one takes its slot. Scale down to the licensed node count, or add nodes at janusedge.com.',
          "Everything a sign-in needs lives in the database: sessions, OIDC state, the pending step between password and authenticator code. Two or more replicas behind one Service work without sticky sessions; a person can enter their password on one pod and their code on another. Rate limits divide by the live node count automatically. The Helm chart defaults to one replica (what the Community key covers); for HA with a Business key set replicaCount to 2 or more, within the key's node count. The chart adds a PodDisruptionBudget (one pod may be down at a time, so a one-replica install can still drain its node) and anti-affinity; SQLite mode is single-writer and stays at one.",
        ],
      },
      {
        heading: 'Update check',
        body: [
          'Off by default. Set JANUS_UPDATE_CHECK=true and the gateway asks janusedge.com once a day for the latest release, sending only the running version, the edition and this gateway\u2019s instance id. The answer (a newer version, release notes, or an advisory) is shown under Administration \u2192 Settings \u2192 License & updates \u2192 Updates and nowhere else; nothing is downloaded or changed. JANUS_OFFLINE=true forces it off for air-gapped deployments.',
        ],
      },
      {
        heading: 'Perpetual keys and upgrades',
        body: [
          'A perpetual key carries a maintenance date. Any release published on or before that date runs forever. A newer release checks the key before touching the database and exits with a clear message, so the previous version restarts cleanly. Renewing maintenance at the portal issues a key with a later date.',
        ],
      },
    ],
  },
  {
    slug: 'admin/operations',
    title: 'Operating Janus',
    summary: 'Configuration, retention, health checks, and observability.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Configuration',
        body: [
          'Administration → Settings owns gateway configuration: General, Sign-in & provisioning, License & updates, Troubleshooting, and System status. Personal settings remain under the account menu, with Account, Security, Appearance, and Regional sections. Each card keeps its own save controls; switching workspace sections retains unsaved drafts in memory, not across reloads.',
          'Configure and test OIDC or direct LDAP sign-in under Settings → Sign-in & provisioning; SCIM 2.0 provisioning is separate. Administration → People has Users, Groups, and Teams. People → Teams owns organization-wide creation, CSV import, membership roles, join-request decisions, group mappings, quota delegation, and deletion. Deleting a team switches API keys, Chat conversations and “Working under” selections that use it to personal context; their owners get a notification. Usage history keeps the team name. The top-level Team workspace is informational: it shows only your actual memberships, members, usage, and quotas, even for administrators. Administrator permissions alone do not make a team one of your memberships. Model access still requires Grants. CSV imports validate the complete upload and apply all rows or none.',
          'Deleting a person disables the account and revokes their API tokens at once; their share links stop working. Their chats, files, memories, saved prompts, chat settings, share links and personal subscriptions are kept for 30 days — the list shows “Deleted — held until <date>”. Choose Restore to bring the person and everything back, or open the person and choose Delete content now (POST /api/v1/admin/users/{id}/purge) to delete it straight away. After 30 days it is deleted automatically. Usage history and the audit log are kept as before. If your directory deletes someone through SCIM and provisions them again within 30 days (same user name or email, or the same external ID), they get their account and content back.',
          'Personal subscriptions: one provider account can be connected by one person only, unless you turn on Let more than one person connect the same account (Settings → General → Personal subscriptions, off by default). Each person then signs in to the provider themselves and has their own connection, model choices and history; requests stay under the name of the person who made them. They share the account’s limits, and the provider’s terms may not allow sharing between people. The connection list marks these accounts as Shared account; the people using one are not told about each other. When you turn it off again, people who are connected stay connected and can reconnect to the account they have, and nobody new can join. While someone else still has an account connected, removing one connection deletes only that person’s stored sign-in and does not end it at the provider. Audit log: subscription_sharing_updated.',
          'Deployment settings come from environment variables; nothing is hardcoded. Gateway behavior that administrators change at runtime — file storage, additional sign-in providers and the directory, feature flags, Chat, troubleshooting — is set in the app and stored in the database. JANUS_ENCRYPTION_KEY is always required. An identity provider is optional: without one, people sign in with Janus accounts. If you set JANUS_OIDC_PROVIDER_URL you must also set JANUS_OIDC_CLIENT_ID and JANUS_OIDC_CLIENT_SECRET.',
          'JANUS_DATABASE_URL selects the database: a postgres:// URL for production, or a sqlite:// URL. When it is unset the gateway defaults to embedded SQLite at /data/janus.db — single-node evaluation mode — and logs a prominent startup warning; Settings → System status shows which backend is in force.',
          'Startup validates every required variable and dependency, and exits with a message naming what is missing rather than failing later under load.',
          'Feature flags are the exception to environment-variable configuration: they are runtime database settings toggled on Admin → Settings → General, audit-logged, and applied without a restart. The spend_emphasis flag chooses whether dashboard graphs open on the Spend metric (on) or the Tokens metric (off, the shipped usage-emphasis default); viewers can still switch metrics per graph, and links with an explicit metric keep it.',
        ],
        code: {
          language: 'bash',
          code: `JANUS_DATABASE_URL=postgres://janus:…@postgres:5432/janus
JANUS_ENCRYPTION_KEY=$(openssl rand -hex 32)
JANUS_OIDC_PROVIDER_URL=https://id.example.com/application/o/janus
JANUS_OIDC_CLIENT_ID=janus
JANUS_OIDC_CLIENT_SECRET=…
JANUS_BOOTSTRAP_ADMIN_EMAILS=alice@example.com,bob@example.com
JANUS_PUBLIC_URL=https://janus.example.com
JANUS_TRUSTED_PROXIES=10.0.0.0/8`,
        },
      },
      {
        heading: 'Linux server install',
        body: [
          'On a Linux server with systemd, the release installer sets Janus up as a service: sudo python3 install.py --admin-email you@example.com --hostname ai.example.com. It runs as the unprivileged janus user with HTTPS on port 443, redirects port 80 to HTTPS, creates a self-signed certificate on first install, and creates the first administrator before the gateway listens beyond loopback.',
          'Configuration, including the encryption key, lives in /etc/janus/janus.env; back it up with the database in /var/lib/janus. Apply edits with sudo systemctl restart janus. SQLite is the default and suits a single server for a small team; pass --database-url postgres://… on first install for PostgreSQL.',
          'Replace the certificate with sudo janus-ctl cert install --cert fullchain.pem --key privkey.pem, which checks that the key matches and that the certificate has not expired, or with sudo janus-ctl cert acme --domain ai.example.com for a Let’s Encrypt certificate that renews automatically (it needs a public DNS name and port 80 reachable from the internet). sudo janus-ctl status shows the service, readiness and certificate expiry; sudo janus-ctl upgrade --version V installs another release after backing up a SQLite database.',
        ],
        code: {
          language: 'bash',
          code: `curl -fLO https://github.com/Torvanis/janus/releases/latest/download/install.py
sudo python3 install.py --admin-email you@example.com --hostname ai.example.com
sudo janus-ctl cert install --cert fullchain.pem --key privkey.pem
sudo janus-ctl status`,
        },
      },
      {
        heading: 'Health and readiness',
        body: [
          'GET /healthz reports liveness with no dependency checks. GET /readyz returns 503 only when the database is unreachable, the replica is shutting down, or the replica is over the license node limit for longer than 15 minutes (reason license_node_limit; see Licensing); wire it to your readiness probe so a replica never receives traffic it cannot serve. It also checks the environment-configured identity provider (if any), but an outage there does not make the replica unready: the provider is shared by every replica, so failing readiness on it would take all of them out at once and stop API-token traffic that never needs it. /readyz instead stays 200 with "degraded": true, sign-in reports the provider as unavailable, and API tokens and existing sessions keep working. Admin-added providers and the directory are not checked.',
          'The identity-provider check tolerates transient faults: a single failed discovery probe (for example a connection refused while the provider restarts) is retried immediately and does not make the replica unready. Two consecutive failed probe rounds mark the provider unreachable (about 40 seconds after it goes down), and a recovered provider is noticed within about 5 seconds. A replica that starts while the provider is down is ready and degraded in the same way, logs one ERROR line ("identity provider not reachable at startup") and keeps trying; a wrong JANUS_OIDC_PROVIDER_URL looks the same, so check that line after changing it. Each replica logs one WARN line ("identity provider unreachable; replica stays ready (degraded)") when the outage is confirmed and one INFO line when the provider answers again, never on every probe; each failed probe is also logged at WARN level with the discovery URL and the underlying error.',
          'Probe settings: check /readyz every 10 seconds with a 5-second timeout and mark the replica unready after 3 failures (the Helm chart’s defaults).',
        ],
      },
      {
        heading: 'Email',
        body: [
          'Janus sends alert emails and scheduled report emails through one SMTP server, set with environment variables only: JANUS_SMTP_HOST (unset turns email off; Settings → System status and Report delivery then say so), JANUS_SMTP_PORT (default 587), JANUS_SMTP_USER and JANUS_SMTP_PASSWORD (sign-in, sent only over TLS unless the server is on localhost), and JANUS_SMTP_FROM (default janus@localhost). Restart Janus after changing them.',
          'Port 587 uses STARTTLS when the server offers it, and port 465 uses TLS from the start. The server’s certificate is checked against the same trust store as every other outbound connection. Each send gives up after 15 seconds.',
          'JANUS_SMTP_FROM may be a bare address (janus@example.com) or carry a display name (Janus <janus@example.com>). The From header shows the name, and the bare address is used for the mail envelope. A value that is not an address makes every send fail with a message naming JANUS_SMTP_FROM.',
          'Providers such as Amazon SES send only from a domain or address you have verified with them, and refuse any other sender (SES answers 554). Verify the sending domain first, and publish its SPF, DKIM and DMARC records so mail is not marked as spam. With SES, use the SMTP credentials SES creates (not your access keys) and the endpoint for your region, for example email-smtp.us-east-1.amazonaws.com on port 587.',
          'To check the settings, open Administration → People & Usage → Report delivery: it shows the server, sender and whether sign-in is set, and Send test email sends a message to your own address.',
        ],
        code: {
          language: 'bash',
          code: `JANUS_SMTP_HOST=email-smtp.us-east-1.amazonaws.com
JANUS_SMTP_PORT=587
JANUS_SMTP_USER=…
JANUS_SMTP_PASSWORD=…
JANUS_SMTP_FROM="Janus <janus@send.example.com>"`,
        },
      },
      {
        heading: 'Retention',
        body: [
          'Usage events are kept for JANUS_USAGE_RETENTION_DAYS (365 by default) and audit entries for JANUS_AUDIT_RETENTION_DAYS (730). A purge job runs daily at JANUS_PURGE_JOB_TIME_UTC and reconciles quota ledgers afterwards. The same job deletes in-app notifications after 90 days, chats a person deleted 30 days after the delete, and the content of deleted people once their 30-day hold ends. Violations and Usage insights results are never kept longer than the request log (JANUS_USAGE_RETENTION_DAYS); within that, violations keep their own 30-day (90-day for prompt injection and content safety) limit and Usage insights its own setting.',
          'The gateway never persists prompt or response bodies of API calls, including in debug logs — with one deliberate exception: troubleshooting mode, described below, which an administrator must switch on. Janus Chat is different by design: it keeps each person’s conversations and attachments, encrypted with the gateway key, until they are deleted. When someone deletes a chat it disappears at once and is removed for good, with its files, 30 days later (a temporary chat right away). A file that file storage cannot delete at that moment is tried again every day.',
        ],
      },
      {
        heading: 'Troubleshooting mode',
        body: [
          'When a client keeps failing and the request log’s metadata is not enough, Administration → Settings → Troubleshooting starts a capture session (24 hours by default, up to one week; No expiry is also offered, with a warning, and runs until you disable it). Starting a session needs a Business key. While it is active, requests matching its filter have their headers — Authorization, Cookie, API-key and other sign-in token headers always redacted — and, optionally, their request and response bodies captured. Captured bodies are exactly what the client sent and received: they are taken before any Security Gateway redaction and regardless of a policy’s Keep prompt-injection request bodies setting, and they include messages from people covered by Child Safety. One thing is left out: the sound of voice calls, voice samples and Read aloud in Chat. The capture says so in its place and keeps the text. A client’s own request to /v1/audio is captured with its sound. Leave Request bodies and Response bodies off under What to capture when you only need headers and metadata. While bodies are captured, everybody whose requests can match by person or group sees a notice with the end time on every page of the web app; people who only use an API token are not told, so tell them yourself. The filter combines models, users or service tokens, groups, upstreams, error codes, HTTP statuses, success/failure and token-size thresholds on each direction with AND or OR; optional Require (every rule must match) and Exclude (any match keeps a request out) gates narrow it further. An empty filter captures everything and is warned about. Reading what was captured is on the audit log: downloading one request\u2019s capture (troubleshooting_capture_downloaded, with the request and the person it belongs to), a bulk export (troubleshooting_exported) and viewing classifier calls (troubleshooting_classifier_runs_viewed).',
          'Every session declares a retention policy — maximum age, maximum number of captures, maximum total size, at least one required — enforced hourly and on demand with Run cleanup now. Bodies are stored in the database by default or, when JANUS_TROUBLESHOOT_DIR is set on the gateway, as files under that directory; either way they can be encrypted at rest with the gateway key, and the panel warns prominently when they are not. When File storage (below) is set to S3-compatible, a third choice, Object storage, writes the bodies to that bucket under troubleshoot/<date>/<capture>/, always encrypted by Janus before upload. Purge all captured data removes everything at once.',
          'Captured rows in Administration → People & Usage → Requests gain a Download control (also in the detail drawer) serving a tar.gz with manifest.json, request/headers.json, request/body.*, response/headers.json and response/body.*. Export all streams every capture in one archive with a captures.jsonl index — one JSON document per request — and an Athena table definition in README.txt for bulk analysis or replay validation. Enabling, updating, disabling, purging and exporting are all audit-logged.',
        ],
      },
      {
        heading: 'File storage',
        body: [
          'Files Janus keeps — chat attachments and, optionally, troubleshooting capture bodies — live in one admin-chosen place: Admin → Settings → General → File storage. Database (the default) keeps them in the Janus database and needs nothing else. S3-compatible sends them to a bucket on AWS S3, SeaweedFS, Ceph or any other S3-compatible service: enter the endpoint, bucket, region, path-style addressing (needed by most self-hosted servers), an optional key prefix, the access key ID and secret, and an optional CA bundle for a private CA. Test connection writes, reads back and deletes a probe object with the values on screen before you save; it reports the provider’s own error, such as SignatureDoesNotMatch for a wrong secret.',
          'Every file is encrypted by Janus with the gateway key (AES-256-GCM) before it is stored, so neither the database nor the storage provider ever sees its contents. The secret access key is stored encrypted and never shown again; leave the field blank to keep it. A stored secret stays with the server it was saved for: this applies to the storage secret key, a provider API key, the directory bind password and an identity provider\u2019s client secret. Changing the address to a different server (another host, port or scheme), or testing against one, asks for the secret again, so the stored one is never sent somewhere new. A change of path on the same server keeps it. Janus creates the bucket on first use when it does not exist. Single files are limited to JANUS_STORAGE_MAX_OBJECT_BYTES (25 MiB by default).',
          'Switching backends does not move existing files: they stay where they are and remain readable, because every file records which backend holds it. Only new files go to the new backend.',
          'A deployment can fix the choice instead with JANUS_STORAGE_MODE (database or s3) and JANUS_S3_ENDPOINT, JANUS_S3_BUCKET, JANUS_S3_REGION (default us-east-1), JANUS_S3_PATH_STYLE, JANUS_S3_PREFIX, JANUS_S3_ACCESS_KEY_ID, JANUS_S3_SECRET_ACCESS_KEY and JANUS_S3_CA_FILE. The card then shows those values as Set by the deployment and only offers Test connection. With the Helm chart, pass them under extraEnv, with the secret access key from a Secret.',
        ],
      },
      {
        heading: 'Observability',
        body: [
          'Prometheus metrics are served at GET /metrics on a port of their own (JANUS_METRICS_ADDR, default :9464; set it to off to disable), never on the port users reach, so an ingress or load balancer for the application cannot expose them. Point your scraper at that port and keep it inside your network: metrics name every upstream and model and carry usage and spend totals. Deliberately, no metric carries a user or token label: per-person analytics come from the usage-event table instead, which keeps active series bounded.',
          'Logs are structured JSON on stdout. The Authorization header, API keys, and request bodies are excluded by construction. Each “http request” line names the signed-in person (user_id) and the request ID. If a request crashes inside Janus, the request log still has its row, and the “panic recovered” line with the same request ID carries the stack to send to support.',
          'The console sends a content security policy: its pages run script only from the gateway itself and connect only to the gateway, so if model output ever got past the renderer as script it could neither run nor send anything out. JANUS_CONTENT_SECURITY_POLICY sets how it is sent: report-only (the default for now: nothing is refused, and each thing that would be is logged as “content security policy violation” with the directive, what was blocked and the page), enforce, or off. The rules against framing the console are enforced in every mode. If you add your own script or font host in front of Janus (an analytics tag injected by a proxy, for example), it will appear in those log lines, and enforce will stop it.',
          'Alert delivery is split in two on purpose. Alerts the gateway can observe itself (quota thresholds, upstream down) are sent by the Janus process using JANUS_SMTP_* and the alert rules configured in Admin \u2192 Alerts. Infrastructure alerts \u2014 gateway down, database replication lag over ten seconds \u2014 are evaluated by Prometheus (deploy/compose/prometheus/alert-rules.yaml) and must not depend on the gateway being healthy, so they are delivered by Alertmanager: enable the compose monitoring profile and set the ALERTMANAGER_* variables (SMTP for email to the admin, ALERTMANAGER_WEBHOOK_URL for a webhook). Running Prometheus without Alertmanager leaves those alerts visible in the Prometheus UI but delivered nowhere. Outside the reference compose stack, attach your own Alertmanager and point it at the same rules.',
          'Alert rules (Administration → Safety & Security → Alerts) pick a trigger. Besides quota warnings and breaches, Upstream unreachable, System events and Child Safety, there are: Pool member taken out of rotation (a load-balanced alias stopped sending requests to one member after repeated failures; sent once per ejection); Personal subscription needs reconnecting (sent to the person whose subscription it is, when Janus can no longer renew their sign-in); License expiring or expired (weekly in the last 30 days unless the license renews by itself and its last sync is healthy, then daily in the grace period and after expiry); and Chat replies failing (at most once per model every 15 minutes).',
          'Severity is the lowest severity this rule sends by email or webhook. Critical sends only critical alerts and Info sends everything. Recovered notices are always sent. The in-app inbox receives every alert regardless.',
          'Send test sends a test alert through every channel of the rule and shows the error if one refuses it; the email goes only to you. Emails go to each person separately, so one address that no longer works costs nobody else the alert. A webhook has 10 seconds to answer. A delivery that fails is tried twice more, and one that is given up is logged and counted in janus_alert_dispatch_total.',
          'A webhook receives trigger, severity, title, text, body, data and sent_at. For quota alerts, data holds the raw current and limit figures and their unit: nano_usd (billionths of a US dollar), seconds, or count.',
          'With several replicas, Upstream unreachable, Security classifier unavailable, pool ejection, license, Chat failure and Child Safety blocked notices are deduplicated in the database, so the cluster sends each once.',
        ],
      },
    ],
  },
  {
    slug: 'admin/fips-edition',
    title: 'Janus FIPS edition',
    summary:
      'The separate build whose cryptography runs in a FIPS 140-3 validated module, what it changes, and how to prove which edition is running.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'What it is',
        body: [
          'The Janus FIPS edition is a separate build of the same Janus source. Its cryptography runs in the Go Cryptographic Module v1.0.0, FIPS 140-3 validated under CMVP certificate #5247, operating in approved mode. It ships as the ghcr.io/torvanis/janus:<version>-fips image (linux/amd64 and arm64) and as janus-fips standalone binaries and offline image archives for Linux, from the same commit and release as the default edition.',
          'The module is what is validated. Janus itself is not “FIPS validated” or “FIPS certified”, and an authorization to operate belongs to your authorizing official for your system.',
          'Run the FIPS edition when you need cryptography in a FIPS 140-3 validated module: U.S. federal, DoW (DoD) or FedRAMP-style environments, or a contract that requires it. Everyone else runs the default edition.',
        ],
      },
      {
        heading: 'License and database',
        body: [
          'The FIPS edition is a Business feature: Business, Enterprise and trial keys include it, Community does not. It refuses to start unless the installed key verifies and is a business or enterprise edition key (trial keys are). With no key, a Community key, or a key that fails verification, it exits with one line saying what is required and “Start a free trial at https://janusedge.com/pricing”.',
          'An expired Business key, even past its grace period, keeps the gateway running: expiry never disrupts a running deployment. The check reads the key’s edition, not its feature list, so Business keys issued before the fips_edition feature existed qualify. It needs no network: mount the key and set JANUS_LICENSE_FILE, which also works for a first install in an air-gapped enclave.',
          'The FIPS edition runs on PostgreSQL only. It refuses to start on SQLite, including the embedded default when JANUS_DATABASE_URL is unset. For the documented STIG configuration, also set JANUS_STIG_PROFILE=true (see the STIG configuration profile page).',
        ],
      },
      {
        heading: 'What is the same',
        body: [
          'Both editions protect Janus’s own data with the same approved algorithms: AES-256-GCM with a module-generated random nonce for secrets at rest, HKDF-SHA-256 for subkeys, PBKDF2-HMAC-SHA-512 (400,000 iterations) for passwords, HMAC-SHA-256 for recovery codes and token digests, and TLS 1.2 or newer for direct TLS. Stored data has one format, so moving between editions needs no database migration.',
        ],
      },
      {
        heading: 'What the FIPS edition switches off',
        body: [
          'Authenticator codes with HMAC-SHA-1 (the common default): new enrollments use HMAC-SHA-256 and the QR code says so. Apps that honor the setting work, for example 1Password, Bitwarden, Aegis, 2FAS, FreeOTP and Yubico Authenticator; some apps ignore it, and then the first code is not accepted during setup. Existing SHA-1 enrollments are refused with a message asking the person to set up two-factor again; recovery codes still sign them in. For DoW deployments, rely on your identity provider for MFA (CAC/PIV) and keep local accounts as break-glass.',
          'Passwords and recovery codes stored as bcrypt by releases before PBKDF2: bcrypt is not compiled in, so these accounts need an administrator password reset. Accounts that signed in once on a recent default-edition release are already on PBKDF2.',
          'Report export as PDF (the PDF library needs SHA-1, MD5 and RC4): use Excel, CSV or JSON. Reading encrypted PDF attachments in Janus Chat: attach an unencrypted copy.',
          'JANUS_DEV_AUTH is not compiled in; setting it stops startup. LDAP skip_verify and an upstream’s Allow untrusted certificate are refused; trust the CA under Administration → Settings → Certificates (or JANUS_CA_DIR). The DoD PKI root CAs are trusted by default (JANUS_TRUST_DOD_ROOTS).',
          'Administration → Settings → System status → Cryptography lists all of this at runtime, with the module version, the certificate, FIPS 140-3 mode, and how many local accounts still need a password reset or a new authenticator.',
        ],
      },
      {
        heading: 'Proving which edition is running',
        body: [
          'Every binary answers --fips-status with its edition, module version, FIPS 140-3 mode and restricted features, and exits non-zero when the FIPS edition would refuse to start. The FIPS edition refuses to start unless it runs the validated module in FIPS mode (for example, GODEBUG=fips140=off stops it). The startup log carries one “cryptography” line with the same facts, and the image contains the build-time output at /fips-status.json.',
          'CI runs the whole test suite a second time as the FIPS edition in Go’s strict fips140=only mode, where any non-approved algorithm fails the build. Government audit artifacts (STIG checklist, FIPS statement, scan reports) describe the FIPS edition and name the exact image tag and digest they were produced against.',
        ],
        code: {
          language: 'bash',
          code: `docker run --rm ghcr.io/torvanis/janus:<version>-fips --fips-status
# "edition": "fips", "module_version": "v1.0.0",
# "validated_module": true, "cmvp_certificate": "#5247", "fips140_enabled": true`,
        },
      },
      {
        heading: 'Moving to the FIPS edition',
        body: [
          'Remove JANUS_DEV_AUTH and any LDAP skip_verify setting, then change the image to :<version>-fips. No migration runs. Afterwards, check System status → Cryptography and reset the passwords it lists; people with a SHA-1 authenticator set up two-factor again. Moving back to the default edition is safe: it reads everything the FIPS edition wrote.',
        ],
      },
    ],
  },
  {
    slug: 'admin/subscription-tools',
    title: 'Subscription tools via the inspecting proxy',
    summary:
      'Claude Code, Codex, Gemini CLI and similar tools signed in with each person’s own plan: what Janus sees, how it blocks, certificates, setup per tool, the built-in tool checks, and the limits.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'What it is',
        body: [
          'People keep signing in to their tools with their own vendor plan: a Claude Team, Enterprise or Pro seat, a ChatGPT sign-in, a Google sign-in. Their tool sends its traffic through the Janus inspecting proxy (HTTPS_PROXY). Janus opens only the AI API sites it is told to check, reads each model request, checks it against your Security Gateway policies, records it, and either passes it on unchanged or blocks it. The vendor plan pays; Janus charges nothing and counts nothing against quotas or budgets.',
          'Administration → Safety & Security → AI subscription tools shows the proxy’s setup, the certificate, 30 days of activity (per person, tool and provider, and blocks by reason), every recorded call, and files for device management. People set up their own computer on Connect a tool (/connect), shown in their menu while the proxy is on or built-in tool checks are in use.',
        ],
      },
      {
        heading: 'What Janus sees, and what it does not',
        body: [
          'Seen: on the checked sites (JANUS_INSPECT_PROXY_HOSTS; by default the Anthropic, OpenAI, ChatGPT Codex, Google Gemini and Code Assist, xAI and Mistral APIs), each model request’s person, tool, provider, model, policy decision, status and the token counts the provider reports. A call whose provider reports no usage shows “Not reported”, never 0.',
          'Not seen: sign-in, OAuth and telemetry sites and every other site. They are passed through unread (or refused with JANUS_INSPECT_PROXY_UNKNOWN_HOSTS=deny). Janus never stores, logs or reuses vendor credentials (only a short fingerprint), never changes a request or a reply, and never sends a request of its own with someone’s vendor sign-in.',
          'Tools also make side calls on the checked sites (Claude Code makes about 17 per run: account, settings, event logging, MCP server lists). They are relayed without a policy check and are not listed, unless they are refused.',
        ],
      },
      {
        heading: 'Blocking',
        body: [
          'A model request that breaks a Security Gateway rule is answered with an error in the tool’s own format (“Blocked by Janus: …”) and never reaches the provider. A redact rule blocks here, because the proxy never changes a request. Blocks are listed under Security → Violations and on the Activity tab.',
          'Per group, People → Groups → Subscription AI tools sets Allow or Block. A member of any group set to Block has every request on the checked sites refused, with a message pointing to Janus Chat and to the Quick start for using a Janus key instead.',
          'Child Safety: every child Child Safety covers is refused, whatever their groups say. Child Safety works by guiding the model on each turn, which the proxy cannot do without changing requests; children use Janus Chat, or a tool pointed at Janus with a Janus key, where Child Safety applies to every turn.',
          'WebSockets: Codex signed in to ChatGPT opens a WebSocket first, and nothing sent over one can be checked. When a Security Gateway check covers the person, Janus answers 426 and Codex goes on over HTTPS, where each request is checked. When none does, the WebSocket is relayed and Activity lists it as “WebSocket, not inspected”.',
          'JANUS_INSPECT_PROXY_FAIL_MODE decides a request whose policy check fails or times out: closed (the default) blocks it, open lets it through and records the decision as “Check failed”.',
        ],
      },
      {
        heading: 'Certificates',
        body: [
          'Janus makes a certificate for each checked site on the fly, signed by an intermediate CA you provide (JANUS_INSPECT_PROXY_CA_CERT and JANUS_INSPECT_PROXY_CA_KEY; give the intermediate pathlen:0). Every computer must trust the root that signed it. Set JANUS_INSPECT_PROXY_CA_ROOT to that root: Janus checks at startup that it signs the intermediate (and warns if it does not) and hands it out at /inspect-proxy/ca.pem, with no sign-in needed because it is a public certificate. Without it, the intermediate is handed out, which Node tools such as Claude Code and Gemini CLI refuse.',
          'Compare the SHA-256 fingerprint shown in Janus before installing; the install scripts on the Device setup tab and on Connect a tool refuse a file whose fingerprint differs. Node tools read NODE_EXTRA_CA_CERTS (the certificate alone, added to their list). Codex reads CODEX_CA_CERTIFICATE and Python tools SSL_CERT_FILE or REQUESTS_CA_BUNDLE; these replace the whole list, so point them at the bundle the scripts write (the usual public roots plus the Janus root), or tools fail on every other site.',
          'The status card warns 30 days before the root expires. Replacing it means installing the new root everywhere before switching.',
        ],
      },
      {
        heading: 'Setting up a computer',
        body: [
          'HTTPS_PROXY is http://NAME:KEY@PROXY-ADDRESS, where KEY is the person’s Janus API key (the user name is ignored). The address is JANUS_INSPECT_PROXY_PUBLIC_ADDR, by default the host of JANUS_PUBLIC_URL with the proxy’s port. A key that is missing, revoked or belongs to a disabled person gets 407 from the proxy. A key that stops being valid while a connection is open is refused at the next request on a decrypted host, and within a minute on a host that is only tunneled; the connection is then closed. Service tokens work too and are never refused by the group rule.',
          'Claude Code: HTTPS_PROXY and NODE_EXTRA_CA_CERTS, in the shell or in the env block of ~/.claude/settings.json. Its managed-settings.json (Device setup tab) can set NODE_EXTRA_CA_CERTS and forceLoginOrgUUID for everyone; HTTPS_PROXY stays per person because it carries their key. Codex: HTTPS_PROXY and CODEX_CA_CERTIFICATE. Gemini CLI, GitHub Copilot CLI and Cursor CLI: HTTPS_PROXY and NODE_EXTRA_CA_CERTS. Other tools: HTTPS_PROXY plus the certificate setting of their runtime.',
          'NO_PROXY: the generated lines also add Janus’s own host (from JANUS_PUBLIC_URL) to NO_PROXY, keeping any value already set. A tool’s built-in checks call Janus itself, and the proxy refuses private addresses, so those calls must not go through it.',
          'To check a computer, run the tool once and open Connect a tool: the person’s last 10 calls through Janus are listed there.',
        ],
        code: {
          language: 'bash',
          code: `export HTTPS_PROXY="http://pat:janus_…@janus-proxy.example.com:3128"
export NO_PROXY="janus.example.com\${NO_PROXY:+,$NO_PROXY}"
export NODE_EXTRA_CA_CERTS="$HOME/.janus/janus-proxy-ca.pem"
claude`,
        },
      },
      {
        heading: 'Built-in tool checks',
        body: [
          'Claude Code, Codex, Gemini CLI, Cursor and GitHub Copilot CLI can also ask Janus themselves, through their hooks: before a prompt is sent, before a tool runs and after it ran. They need no proxy: each tool sends the step to JANUS_PUBLIC_URL/api/v1/hooks/<tool> (claude-code, codex, gemini-cli, cursor, copilot) with the person’s Janus key from the JANUS_API_KEY variable. The Device setup tab writes the settings: Claude Code managed settings (paste them into the Claude admin console under Organization settings › Claude Code › Managed settings for Team and Enterprise, or deploy managed-settings.json by device management), Codex’s /etc/codex/requirements.toml or hooks.json, Gemini CLI’s settings.json (/etc/gemini-cli/settings.json for a computer, ~/.gemini/settings.json for one person), Cursor’s hooks.json (/etc/cursor/hooks.json, /Library/Application Support/Cursor/hooks.json, or ~/.cursor/hooks.json; the editor and cursor-agent) and a Copilot CLI hooks file (/etc/github-copilot/policy.d/janus.json, or ~/.copilot/hooks/janus.json). Except for Claude Code’s HTTP option, each check is a curl command (macOS and Linux), and curl must trust Janus’s certificate: install your company certificate in the operating system’s store.',
          'Claude Code offers two ways to reach Janus. Command (the default) runs curl and works with any Janus address. HTTP is Claude Code’s own web hook; Claude Code refuses it when the Janus host resolves to a private or link-local address (only loopback is allowed), so use it only when Janus has a public address.',
          'Events Janus judges: Claude Code and Codex UserPromptSubmit, PreToolUse and PostToolUse; Gemini CLI BeforeAgent, BeforeTool and AfterTool; Cursor beforeSubmitPrompt, beforeShellExecution, beforeMCPExecution, beforeReadFile (the file’s content before the model reads it), postToolUse and afterFileEdit; Copilot CLI userPromptSubmitted, preToolUse and postToolUse. Gemini CLI and Copilot CLI were checked against the real tools; Cursor follows its documentation, because Cursor needs a Cursor account to run.',
          'What Janus sees: the prompt text; each tool call’s name and the input it acts on (a shell command, the text a file write or edit puts on disk, a web address, an MCP tool’s arguments); and the tool’s output. It records who, which tool, which step, the decision and how long the check took, never the prompt or tool content; a finding is listed under Security → Violations as from a tool’s built-in check, stored under your policy’s capture settings like any other.',
          'What it can block: the same rules as the proxy. A person whose group blocks subscription tools, and every child Child Safety covers, has every prompt and tool call refused with the pointer to Janus Chat. Your Security Gateway checks run on the prompt and the tool input; a block or redact rule stops the step (Janus never rewrites it). Claude Code shows “UserPromptSubmit operation blocked by hook: Blocked by Janus: …” for a prompt and tells the model a refused tool call was blocked; Codex shows “Blocked by hook”. Gemini CLI drops a blocked prompt and tells the model a refused tool call was blocked; Copilot CLI shows “Blocked by Janus: …” and the model reads “Denied by preToolUse hook”; Cursor shows Janus’s message. Tool output: Codex, Gemini CLI and Copilot CLI replace a flagged output with Janus’s note, so the model never sees it; Cursor withholds a flagged file read and an MCP tool’s output, but for other tool output (a shell command’s) it can only add Janus’s warning, and a file its agent already wrote is recorded as flagged; Claude Code cannot hide output without changing it, so Janus records the finding and tells the model not to repeat, store or send it (Activity shows “Flagged in tool output”). With the proxy on as well, the next model call that carries the output is blocked there.',
          'Time: each step waits for Janus, usually a few milliseconds; a policy with a guard model adds that model’s time. Janus answers within 25 seconds and the generated settings wait 30.',
          'When Janus cannot be reached or refuses the key, “Block if Janus is unreachable” (the default) stops the step; unchecked, the step goes ahead (Claude Code onFailure block or continue, Claude Code 2.1.295 or later). When Janus answers but cannot run a check, JANUS_INSPECT_PROXY_FAIL_MODE decides, as for the proxy. Activity → Source: Built-in checks lists every check; the Overview card shows each tool’s last check.',
          'Cloud sessions (Claude Code on the web) run the managed settings too, but they reach Janus over the internet: they need a JANUS_PUBLIC_URL that is reachable from outside.',
          'Limits: the checks run on the person’s computer, inside the tool. Someone with administrator rights on a computer you do not manage can remove hooks they added themselves, or unset JANUS_API_KEY (which, with the default, stops their tool). Managed settings with “Run only the checks your organization deploys” (Claude Code allowManagedHooksOnly, Codex allow_managed_hooks_only) keep people from adding or removing hooks. Codex asks each person to review and trust a hooks.json once; managed ones are trusted by policy. Codex does not check its hosted tools (web search) this way.',
        ],
      },
      {
        heading: 'Limits',
        body: [
          'The proxy covers only computers that use it. On an unmanaged computer a person can remove HTTPS_PROXY and reach the vendor directly. To enforce it, block direct access to the checked sites at your firewall (allow them only from the Janus proxy), or lock the settings with device management (MDM, Group Policy).',
          'Cloud sessions that run on the vendor’s machines (for example Claude Code on the web) never pass through your network or the proxy.',
          'A tool that pins its own certificates, or ignores HTTPS_PROXY, cannot be checked this way. None of Claude Code, Codex or Gemini CLI does today.',
        ],
      },
    ],
  },
  {
    slug: 'admin/listener-tls',
    title: 'Listener TLS',
    summary: 'Encrypt the hop from your proxy to Janus: an issued certificate, or a temporary self-signed one.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Options',
        body: [
          'By default Janus serves plain HTTP and your ingress or load balancer terminates TLS (declare it in JANUS_TRUSTED_PROXIES). To encrypt the hop from the proxy to Janus too, have Janus serve TLS itself.',
          'Issued certificate: JANUS_TLS_CERT_PATH and JANUS_TLS_KEY_PATH (for example a mounted kubernetes.io/tls Secret, such as one from cert-manager). Renewals are picked up without a restart.',
          'Self-signed: JANUS_TLS_SELF_SIGNED=true. Janus generates the certificate on first start and stores it encrypted in the database, so every replica serves the same one. Names: JANUS_TLS_SELF_SIGNED_NAMES; lifetime: JANUS_TLS_SELF_SIGNED_DAYS (1–1095, default 365).',
          'Strict mode: JANUS_TLS_REQUIRE=true refuses to start unless Janus serves TLS itself.',
        ],
      },
      {
        heading: 'Self-signed: temporary by design',
        body: [
          'Use it for testing, or while an issued certificate is on its way. Under Administration → Settings → Certificates → Janus listener, download the certificate and install it in the proxy as the certificate to trust for the Janus backend.',
          'Regenerate makes a new certificate, served at once (every replica within a minute). Install the new one in the proxy; until then the proxy cannot verify Janus. Regeneration is audited.',
          'Administrators are alerted when the listener certificate is within 30 days of expiry and when it expires. In the STIG profile a self-signed listener certificate is reported as a deviation from the DoD PKI requirement.',
        ],
      },
    ],
  },
  {
    slug: 'admin/certificates',
    title: 'Trusted certificates',
    summary:
      'One trust store for every outbound TLS connection: the host’s roots, the built-in DoD PKI roots, mounted ConfigMaps and files, and certificates uploaded in the app.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'What it covers',
        body: [
          'Every outbound TLS connection Janus makes verifies against one trust store: AI providers and model discovery, identity providers (OIDC), LDAP, S3 object storage, alert webhooks and SMTP, OTLP, personal-subscription vendors. Public web pages read by deep research verify against the host’s roots only.',
          'Changes apply to new connections within seconds, on every replica, without a restart. Revocation checking (JANUS_TLS_REVOCATION) applies on top.',
        ],
      },
      {
        heading: 'Sources',
        body: [
          'The host’s system roots (the image’s CA bundle).',
          'DoD PKI root CAs 3–6, built in and refreshed each release from DISA’s signed PKI/PKE bundle. On by default in the Janus FIPS edition, off otherwise; set JANUS_TRUST_DOD_ROOTS=true or false to choose. Intermediate CAs are not built in: servers send them.',
          'A directory of PEM certificates: point JANUS_CA_DIR at any directory of .pem, .crt or .cer files (on Kubernetes, a mounted ConfigMap or Secret), or JANUS_CA_BUNDLE at one PEM file. The directory is rescanned every 30 seconds, so an edited ConfigMap applies without a restart.',
          'In the app: Administration → Settings → Certificates → Add certificate. Paste a PEM certificate or chain, or choose a file. A private key is refused, and so is an expired certificate. Uploads are stored in the database, shared by every replica, and audited (trusted_certificate_added / trusted_certificate_removed).',
          'Mounted and built-in certificates are listed read-only (“Managed by the deployment”); change them in the deployment.',
        ],
        code: {
          language: 'yaml',
          code: `extraEnv:
  JANUS_TRUST_DOD_ROOTS: "true"   # unset: on for the FIPS edition image
  JANUS_CA_DIR: /etc/janus/ca      # mount your PEM certificates here`,
        },
      },
      {
        heading: 'Expiry',
        body: [
          'Certificates within 30 days of expiry are flagged on the Certificates page and the System status Cryptography card, and administrators get one alert when a certificate enters that window and another when it expires. The built-in DoD roots are refreshed by releases and not alerted on.',
        ],
      },
      {
        heading: 'Allow untrusted certificate',
        body: [
          'An upstream can be set to Allow untrusted certificate (edit the upstream). Janus then skips certificate verification for that upstream’s host only; every other connection is still verified. It applies to https:// upstreams and is audited (upstream_untrusted_tls_changed). Prefer adding the upstream’s CA instead.',
          'The Janus FIPS edition and the STIG profile refuse the setting when saved, ignore a saved one when connecting, and the STIG profile refuses to start while an upstream has it on.',
        ],
      },
    ],
  },
  {
    slug: 'admin/stig-profile',
    title: 'STIG configuration profile',
    summary:
      'JANUS_STIG_PROFILE=true: one switch that sets the STIG defaults, refuses unsafe settings at startup, and makes administrative changes fail closed when they cannot be audited.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'What it is',
        body: [
          'JANUS_STIG_PROFILE=true puts Janus into its documented STIG configuration. It sets the defaults below, refuses settings that would undo them with a named error before serving anything, and logs one “stig profile” line at startup with the profile in force. It works in both editions; run it on the FIPS edition for FIPS 140-3 validated cryptography.',
          'The profile is designed to support your ATO against the DISA Application Security and Development STIG. It is a configuration, not a certification, and the authorization to operate belongs to your authorizing official for your system.',
        ],
      },
      {
        heading: 'License',
        body: [
          'The STIG profile is a Business feature: Business, Enterprise and trial keys include it, Community does not. With the profile on, Janus refuses to start unless the installed key verifies and is a business or enterprise edition key (trial keys are). No key, a Community key, or a key that fails verification stops startup with one line ending “Start a free trial at https://janusedge.com/pricing”. An expired Business key, even past its grace period, keeps the gateway running.',
          'The check reads the key’s edition, so older Business keys without the stig_profile feature name qualify. It reads JANUS_LICENSE_FILE or the key installed under Administration → Settings → License & updates, and needs no network access.',
        ],
      },
      {
        heading: 'Defaults',
        body: [
          'Offline (JANUS_OFFLINE=true): no update check, no license sync, no personal subscriptions; nothing contacts janusedge.com. License sync is pinned off.',
          'Audit retention 913 days (30 months) instead of 730.',
          'Local-account authenticator codes use HMAC-SHA-256 for new enrollments; HMAC-SHA-1 enrollments are refused, and the person sets up two-factor again or uses a recovery code. LDAP skip_verify is refused when saved and ignored at connect time.',
          'Administrative changes fail closed: every state-changing API and SCIM request runs in one database transaction with its audit record. If the audit record cannot be written, the change is rolled back and the request answers 500 audit.write_failed. Janus Chat messages, dry runs and tests, classifier benchmark starts and personal subscription connect/poll are not wrapped: they are not configuration changes, and their handlers use background work.',
          'Certificate revocation checking is hard (JANUS_TLS_REVOCATION=hard): every outbound TLS server certificate, and each intermediate, is checked by stapled OCSP, then the OCSP responder, then the CRL. A revoked certificate, or one whose status cannot be established, fails the connection. JANUS_OCSP_RESPONDER points every OCSP query at an enclave responder. Certificates that publish no OCSP or CRL source are accepted and counted. Outside the profile revocation checking is off unless JANUS_TLS_REVOCATION is soft (revoked fails, unknown is allowed and logged) or hard.',
          'Audit export (CSV) is available to every administrator, in every edition and license state.',
        ],
      },
      {
        heading: 'Refused at startup',
        body: [
          'SQLite: set JANUS_DATABASE_URL=postgres://…. The FIPS edition refuses SQLite too, with or without the profile.',
          'JANUS_DEV_AUTH=true, whatever JANUS_DEV_AUTH_ALLOW_UNSAFE says.',
          'Plain HTTP. JANUS_PUBLIC_URL must start with https://, cookies must stay Secure, and TLS must be terminated by Janus (JANUS_TLS_CERT_PATH and JANUS_TLS_KEY_PATH, or JANUS_TLS_SELF_SIGNED=true) or by a proxy you declare in JANUS_TRUSTED_PROXIES. Janus cannot see whether the proxy-to-Janus hop is encrypted; if your enclave requires it, set JANUS_TLS_REQUIRE=true so Janus refuses to start without serving TLS itself. A self-signed listener certificate is reported as a deviation (APSC-DV-002300).',
          'JANUS_AUDIT_RETENTION_DAYS below 913.',
          'Anything that phones home: JANUS_LICENSE_SYNC=true, JANUS_UPDATE_CHECK=true or JANUS_OFFLINE=false.',
          'A saved LDAP directory with skip_verify on, or an upstream with Allow untrusted certificate on. Add the CA under Administration → Settings → Certificates (or mount it with JANUS_CA_DIR) and turn the setting off.',
          'JANUS_TLS_REVOCATION=off. Use soft while an OCSP responder or CRL is being made reachable from the enclave.',
        ],
        code: {
          language: 'bash',
          code: `JANUS_STIG_PROFILE=true
JANUS_DATABASE_URL=postgres://janus@db.example.mil/janus
JANUS_PUBLIC_URL=https://janus.example.mil
JANUS_TRUSTED_PROXIES=10.42.0.0/16      # the TLS-terminating ingress
JANUS_LICENSE_FILE=/etc/janus/license/janus.lic`,
        },
      },
      {
        heading: 'Security settings it enforces',
        body: [
          'Administration → Settings → Security holds sessions, the sign-in notice, lockout, passwords, audit forwarding and smart cards (see Security settings). With the profile on, every value is read with the STIG values as a floor, and saving a weaker value is refused with the control named.',
          'Idle sign-out ≤ 15 minutes for people and ≤ 10 for administrators (APSC-DV-000070/000080); at most 3 sessions per person; the DoD Notice and Consent banner acknowledged before any sign-in (APSC-DV-000520/000530); lockout after 3 failures in 15 minutes until an administrator unlocks (APSC-DV-000500/000510); passwords of 15 or more characters with upper case, lower case, digit and special, 8 characters changed, 24-hour minimum and 180-day maximum age, and none of the last 5 (APSC-DV-001680..001780).',
          'Sign-in, sign-out, failures, lockouts, time-outs and access-denied are always audited with the source address and outcome. Audit forwarding to syslog or a SIEM and smart-card (CAC/PIV) sign-in are on the same page; they need a destination and the DoD roots, so the profile does not switch them on by itself.',
        ],
      },
    ],
  },
  {
    slug: 'admin/security-settings',
    title: 'Security settings',
    summary:
      'Session time-outs, the sign-in notice, lockout, password rules, audit forwarding to syslog or a SIEM, and smart-card (CAC/PIV) sign-in.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Where',
        body: [
          'Administration → Settings → Security. Saving is audited (security_policy_changed) and every replica applies it within 10 seconds. The defaults keep Janus as it was; Start from a baseline (NIST SP 800-63B, PCI DSS 4.0, FedRAMP Moderate or the DoD STIG) and Apply baseline fills in its values for you to review and save; only the STIG is enforced, by the STIG profile.',
        ],
      },
      {
        heading: 'Sessions',
        body: [
          'Idle sign-out for people and for administrators, the longest session, and a limit of sessions per person (a new sign-in ends the oldest). JANUS_SESSION_IDLE_TIMEOUT_HOURS and JANUS_SESSION_TTL_HOURS remain upper bounds. Only what the person does counts as activity, not the app refreshing by itself. What they say in a voice call in Chat counts, as typing does; silence, an open microphone and the voice’s own speech do not, so with the short limits of the DoD settings a call in which the person says nothing is ended by the sign-out; a minute before the limit the person is warned and can stay signed in.',
        ],
      },
      {
        heading: 'Sign-in notice',
        body: [
          'When on, the notice is shown before every sign-in method and nothing is offered until the person acknowledges it; the server refuses a sign-in without a fresh acknowledgment. Use the DoD Notice and Consent text fills in the standard DoD banner. Editing the text makes people acknowledge again.',
        ],
      },
      {
        heading: 'Lockout and passwords',
        body: [
          'After the set number of failures within the window, the sign-in name is locked for the set time, or until an administrator unlocks it under Locked now (0 minutes). It covers Janus passwords and directory sign-in. Password rules (length, character kinds, characters changed, history, minimum and maximum age) apply at the next change; an expired password must be changed at sign-in.',
        ],
      },
      {
        heading: 'Audit log and forwarding',
        body: [
          'Sign-in, sign-out, failures, lockouts, time-outs and access-denied are part of the audit log, each with the source address and outcome. The Audit page filters by kind, outcome, address, action, person and time, searches, and sorts; the export follows the filters.',
          'Audit forwarding sends every record to syslog or a SIEM over UDP, TCP or TLS, as RFC 5424 or CEF. TLS servers are verified against Settings → Certificates. Send a test event shows the exact error. Records wait in a queue and never slow a request; the queue is sent before a replica stops, and records always stay in Janus too.',
        ],
      },
      {
        heading: 'Smart card (CAC/PIV)',
        body: [
          'Adds a Smart card button to the sign-in page. The certificate comes from Janus itself (listener TLS on; Janus asks for an optional client certificate) or from the proxy in front of Janus in a header (X-Forwarded-Client-Cert, escaped PEM or base64), accepted only from JANUS_TRUSTED_PROXIES.',
          'The certificate must chain to an authority under Settings → Certificates (the DoD roots, a mounted bundle or an upload) and passes the revocation check. It is matched to a person by UPN, email or DoD ID number (EDIPI), in the order you choose; an administrator can also set a card identity on a person. Unknown cards are refused unless you allow creating accounts, and administrators can be required to use a card.',
        ],
      },
    ],
  },
  {
    slug: 'admin/bootstrap',
    title: 'Bootstrapping the first administrator',
    summary: 'Break-glass access for a fresh deployment.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Procedure',
        body: [
          'Set JANUS_BOOTSTRAP_ADMIN_EMAILS to a comma-separated list before first start. Any listed address is granted the admin role when it signs in — on first sign-in, or on the next one if the account already exists. The address must be the person’s own: a provider that says it is not verified (email_verified false) grants nothing, and one that says nothing about it (Entra ID) is trusted only when it is the main provider, not when it was added on the Identity providers page. An account that came from a sign-in provider is promoted only when the person signs in through that provider, not with a password or a smart card.',
          'Once a real administrator exists you can unset the variable and restart: roles are stored in the database and persist. Keep it set if you use directory sync (SCIM), because it also protects the listed accounts (see Guard rail). Further promotions happen in Administration → People.',
          'Alternatively, JANUS_ADMIN_GROUPS grants the admin capability to members of the listed identity-provider groups (comma- or space-separated names, matched case-insensitively against the groups the person signs in with — the JANUS_OIDC_GROUPS_CLAIM claim, an added provider’s groups claim, or directory groups — on every sign-in). Unlike the bootstrap list this grant is not sticky: leaving the group, or unsetting the variable, revokes it at the next sign-in, while bootstrap- and UI-granted admin persist.',
          'Removing an administrator group, or removing someone from an admin group (in Janus or through SCIM), takes group-granted administrator access away at once; so does changing an identity provider’s or the directory’s admin groups. Explicit and bootstrap administrators keep it. A person who leaves a group only in the identity provider keeps group-granted access until their next sign-in, because Janus learns those groups at sign-in. Signing in with a Janus password or a smart card says nothing about those groups, so it leaves them, and administrator access that comes from them, as they were.',
          'Administrator groups can also be managed without a redeploy under Administration → People → Groups → Administrator groups, and per identity provider or directory (Admin groups). All of them combine with JANUS_ADMIN_GROUPS and are re-checked at every sign-in, and again whenever one of these lists or a group’s membership changes in Janus.',
        ],
      },
      {
        heading: 'Guard rail',
        body: [
          'In Janus itself nobody can demote, disable or delete the last active administrator. Directory sync (SCIM) does not follow that rule: a person who leaves must lose access, so it switches off every other administrator, even the last one.',
          'Two kinds of account are break-glass administrators, which directory sync never switches off or deletes, and whose API keys it does not revoke: an account whose address is on JANUS_BOOTSTRAP_ADMIN_EMAILS, and the administrator made by first-run setup, as long as they are an administrator. Sync cannot change their address in Janus either. An account from a sign-in provider counts once the person has signed in as an administrator, so sign in once after you add an address to the list. The directory’s request succeeds and reports the account as still active; the audit log (break_glass_kept) and a warning in the server log say what the directory asked for and why Janus kept the account. An administrator can still switch such an account off by hand in Administration → People.',
          'The protection follows the list. If the person signs in through a provider that now gives another address, or you remove the address from the list, the account is an ordinary one again, so update the list when an address changes. When someone on the list leaves, take the address off the list and switch the account off by hand.',
          'Recommended: keep one break-glass administrator that is not in your directory at all, a Janus account with a long password and two-factor authentication, and put its address on the list. It then depends on neither the directory nor the identity provider.',
          'Janus does not switch an account back on that a sync switched off before this protection existed. Another administrator can switch it on under Administration → People (Restore if it was deleted), or the directory can send the person as active again. If no administrator is left, add an address to JANUS_BOOTSTRAP_ADMIN_EMAILS that has no account yet or an active one, restart, sign in with it through your identity provider or directory, and switch the other account on. API keys that the sync revoked stay revoked; create new ones.',
        ],
      },
    ],
  },
  {
    slug: 'admin/test-idp',
    title: 'Test identity provider (Authentik)',
    summary: 'Run a local Authentik to exercise real OIDC sign-in, group sync, and auto-grants.',
    group: 'Admin guide',
    sections: [
      {
        heading: 'Why',
        body: [
          'JANUS_DEV_AUTH bypasses the identity provider entirely, which means the OIDC group-sync and group-based auto-grant paths never run. To exercise them without an enterprise IdP, the reference compose file ships an optional Authentik instance behind the idp profile. It is an evaluation aid: keep it on localhost and never treat it as production identity.',
        ],
        code: {
          language: 'bash',
          code: `cd deploy/compose
# .env additions (see .env.example): AUTHENTIK_SECRET_KEY and
# AUTHENTIK_POSTGRES_PASSWORD are required, both via openssl rand -hex 32.
docker compose --profile idp up -d
# Authentik UI: http://localhost:9000 (akadmin / AUTHENTIK_BOOTSTRAP_PASSWORD)`,
        },
      },
      {
        heading: 'Create the OIDC application in Authentik',
        body: [
          'Sign in as akadmin, then under Applications → Providers create an OAuth2/OpenID provider: authorization code flow, confidential client, redirect URI set to JANUS_PUBLIC_URL + /auth/callback (for the default compose setup that is http://localhost:8080/auth/callback). Leave the default scope mappings — Authentik includes group membership in the standard profile scope.',
          'Then under Applications → Applications create an application named janus with slug janus and attach the provider. The issuer URL Janus needs is the provider\u2019s "OpenID configuration issuer", which for slug janus is http://localhost:9000/application/o/janus/.',
          'Create a few groups (Admin → Directory → Groups) and users, and add the users to groups. On sign-in Janus syncs each user\u2019s group list from the ID token, creates missing groups, and applies any model grants an administrator attached to those groups — this is the auto-grant path.',
        ],
      },
      {
        heading: 'Point Janus at it',
        body: [
          'Set the JANUS_OIDC_* variables and unset JANUS_DEV_AUTH. Authentik has no separate groups scope (groups ride in profile), so narrow JANUS_OIDC_SCOPES accordingly; the groups claim name is the default "groups", so no claim override is needed.',
          'Janus verifies ID-token signatures itself and accepts RS256/RS384/RS512 (RSA) and ES256/ES384/ES512 (ECDSA) signing algorithms. EdDSA-only providers are rejected fail-closed; if sign-in fails with an unsupported-algorithm error, switch the identity provider\u2019s signing key to RS256 (the OIDC default).',
          'A sign-in is finished by the browser that started it: starting one sets a short-lived cookie, and the provider\u2019s redirect back is accepted only with it. A sign-in link opened in another browser, or after 15 minutes, shows \u201cThis sign-in was not started in this browser\u201d; start again from the sign-in page. Sign-ins started at the provider (IdP-initiated) are not supported.',
          'Restart Janus and open the sign-in page: you are redirected to Authentik, and after authenticating, your Janus profile shows the synced groups. Removing a user from a group in Authentik is reflected on their next sign-in.',
        ],
        code: {
          language: 'bash',
          code: `JANUS_DEV_AUTH=false
JANUS_OIDC_PROVIDER_URL=http://localhost:9000/application/o/janus/
JANUS_OIDC_CLIENT_ID=<client id from the provider page>
JANUS_OIDC_CLIENT_SECRET=<client secret from the provider page>
JANUS_OIDC_SCOPES=openid,profile,email`,
        },
      },
      {
        heading: 'What to verify',
        body: [
          'Sign-in round-trip: an Authentik user lands in Janus with their email, name, and groups populated (Admin → People shows the synced groups).',
          'Group sync: change a user\u2019s groups in Authentik, sign them out and back in, and confirm the Janus group list follows.',
          'Auto-grants: attach a model grant to a group in Janus (Admin → Grants), then confirm a group member\u2019s GET /v1/models includes the model with grant_source group.',
        ],
      },
    ],
  },
  {
    slug: 'reference/divergences',
    title: 'Divergences from the original decisions',
    summary: 'Where the shipped system departs from the decision record, why, and what it costs you.',
    group: 'Reference',
    sections: [
      {
        heading: 'TimescaleDB is not used',
        body: [
          'The decision record specified PostgreSQL 16 with TimescaleDB. Usage events are stored in plain PostgreSQL tables with composite time indexes instead. At the specified scale this answers every dashboard query comfortably, and it keeps managed PostgreSQL offerings viable.',
          'If event volume grows an order of magnitude, TimescaleDB can be added additively (CREATE EXTENSION plus converting the usage-event table to a hypertable); every usage query is isolated in one store file.',
        ],
      },
      {
        heading: 'Redis is not used',
        body: [
          'Sessions, OIDC sign-in state, and quota ledgers live in PostgreSQL; credentials are cached per replica in process memory for 60 seconds. This removes a stateful service from the operational surface.',
          'Three consequences to know. First, quota enforcement reads the database ledger: concurrent requests can each pass an almost-exhausted check, so a cap can be overshot by the amount in flight; the reconciliation job trues the ledger up. A replica also keeps each counter for up to 5 seconds, team and rolling quotas included, so it sees what other replicas recorded up to 5 seconds late. Second, revoking an API token or a service token, or moving its expiry into the past, takes effect immediately on every replica: the 60-second credential cache only saves the digest lookup, and each cached hit re-reads the token row. Third, requests-per-minute rate-limit buckets live in process memory per replica, but each replica divides the limit by the number of live replicas, so the configured rate holds across the cluster. For up to 45 seconds after a replica stops, the survivors still divide by the old count and admit slightly less than the limit.',
        ],
      },
      {
        heading: 'OTLP export is built in, not the OTel SDK',
        body: [
          'The decision record called for OpenTelemetry export via the OTel Go SDK. Janus ships a dependency-free OTLP/HTTP exporter instead: when OTEL_EXPORTER_OTLP_ENDPOINT is set, each proxied request produces a root span with quota-check, upstream-call, and usage-write children, and metric snapshots are exported on a configurable interval (default 30s). Export is strictly non-blocking — an unreachable collector yields a rate-limited warning log and nothing else — and the otel_enabled feature flag pauses it at runtime.',
          'The exporter speaks OTLP/HTTP with the JSON encoding, so point the endpoint at a collector\u2019s 4318 port, not the gRPC 4317 one. Without the environment variable there is no export at all; Prometheus /metrics remains the primary surface.',
        ],
      },
      {
        heading: 'SQLite and dev-auth were added',
        body: [
          'Two evaluation conveniences exist that the decision record never asked for: an embedded SQLite backend (JANUS_DATABASE_URL=sqlite://…) and a no-IdP sign-in mode (JANUS_DEV_AUTH=true).',
          'Dev-auth is off by default, requires an explicit opt-in, and logs a startup warning — but it accepts any email address without a password. Never enable it, or SQLite, on a deployment anyone else can reach. Startup enforces this: the process refuses to boot with dev-auth when JANUS_ENV=production or when JANUS_PUBLIC_URL is not loopback/localhost, unless JANUS_DEV_AUTH_ALLOW_UNSAFE=true explicitly overrides it for an isolated demo. Production remains PostgreSQL plus a real identity provider, exactly as specified.',
        ],
      },
      {
        heading: 'URL path shapes differ from the requirement text',
        body: [
          'The requirement text named /api/v1/* as an OpenAI-compatible proxy path and placed admin endpoints under /admin/v1/*. The shipped routing uses a single canonical proxy namespace instead: the OpenAI-compatible surface is PUBLIC_URL/v1/* (this is the base URL to configure in SDKs), the first-party application API is /api/v1/*, and admin endpoints live at /api/v1/admin/* where they share the app API session auth and CSRF protection.',
          'A client that follows the requirement text literally and points an SDK at PUBLIC_URL/api/v1 will reach the application API and get 404/401 JSON errors, not proxy responses. Always use PUBLIC_URL/v1 as the SDK base URL — the /api/v1/me response and the in-app help snippets report exactly this value.',
        ],
      },
    ],
  },
  {
    slug: 'troubleshooting',
    title: 'Troubleshooting',
    summary: 'Symptom-first diagnosis, and what every error code you can receive means.',
    group: 'Reference',
    sections: [
      {
        heading: 'Start with the error code',
        body: [
          'Every error Janus itself returns has a stable `code` in the error body (and a request_id to quote). Find the code in the sections below; the error catalog has the full cause and fix for each. Errors that come from the provider are passed through unchanged and do not use these codes.',
          'Codes of a group: `sign-in-errors` lists those of the sign-in page, `report-errors` those of reports, `team_action_failed` is a refused team change, and `tools_unsupported` a model that cannot call tools.',
          'Streaming requests already returned HTTP 200 before anything could go wrong, so a failure mid-stream arrives as a final `data:` frame with an `error` object instead of an HTTP status. Check the last frame when a stream ends without [DONE].',
        ],
      },
      {
        heading: 'I got a 401: my key is not accepted',
        body: [
          '`policy.token_invalid` — the token is missing, mistyped, revoked, or belongs to a deleted account. Check the API Tokens page: a revoked token shows as revoked. Confirm your client sends `Authorization: Bearer <token>` and not the token alone. On /v1/messages, /v1/messages/count_tokens and /v1/models the token may instead be sent as x-api-key, the way Anthropic clients such as Claude Code (ANTHROPIC_API_KEY) send it.',
          '`policy.service_token_expired` — a service token reached its expiry date. An administrator issues a replacement under Administration → Service tokens.',
          '`authentication_error` — a browser call to the web API had no valid session; it expired after 24 hours or 4 idle hours. Sign in again.',
        ],
      },
      {
        heading: 'I got a 403: I am not allowed',
        body: [
          '`policy.model_not_granted` — the model is not enabled, or you hold no grant for it. Call GET /v1/models to see what you can use; ask an administrator for a grant.',
          '`policy.user_disabled` — an administrator deactivated your account. Every call is refused until it is re-enabled.',
          '`policy.endpoint_blocked` — a policy rule matched the request. The reason field gives the administrator’s explanation, or names the rule and the clause that fired.',
          '`policy.security_blocked` — a Security Gateway check refused the request or withheld the response; error.param names the check (secrets, pii, terms, shape, prompt_injection, content_safety); Child Safety refusals carry no param. Remove the flagged material and retry, or give the request_id to an administrator. If the message names a key that is there twice, send that key once. If the message says the policy fails closed, the classifier was unreachable and nothing matched.',
          '`policy.subscription_reauth_required` — a my/… model uses your personal provider subscription and its sign-in stopped working. Reconnect it on the Subscriptions page.',
          '`policy.service_token_scope` — a service token was used outside /v1. Service tokens only make model calls.',
          '`permission_error` — your account lacks the role for an administrative action.',
        ],
      },
      {
        heading: 'I got a 429: too many requests or quota used up',
        body: [
          '`policy.quota_exceeded` — a token, spend, or request quota is used up. Retrying before reset_at fails the same way; ask for a higher limit if you need one.',
          '`policy.rate_limit` — a per-minute rate limit was exceeded. Wait retry_after seconds.',
          '`policy.voice_limit` — you, or the gateway replica, already have as many voice calls as allowed. End one, or try again in a moment.',
          '`upstream.rate_limit` — the provider throttled the gateway itself. You receive the provider’s own 429 body; the request log records it under this code. Back off and retry. Janus does not retry generative calls for you, because a retry is a second charge — except that a load-balanced managed model hands the request to its next model before anything is generated.',
        ],
      },
      {
        heading: 'I got a 5xx: the model did not answer',
        body: [
          '`upstream.unavailable` (503) — the provider could not be reached or timed out. Retry shortly; an administrator can check the upstream under Administration → Settings → System status.',
          '`policy.managed_model_unavailable` (503) — the managed model (alias) you called points at a missing or disabled model. Your request is fine; call another model until an administrator repairs the alias.',
          '`policy.managed_model_fallback_exhausted` (503) — the alias target is down and its configured fallback cannot take over either. Retry later or report the request_id.',
          '`server_error` (500) — an unexpected gateway fault. Retry once; if it recurs, quote the request_id to whoever runs the gateway.',
        ],
      },
      {
        heading: 'My stream stopped early',
        body: [
          'A voice call that ended: the last error event says why. `policy.voice_limit` means the longest call or the longest silence was reached. `policy.voice_event_refused` does not end a call; it answers one event that was not passed on.',
          'Read the last frame. `upstream.stream_interrupted` means the provider dropped the connection or closed the stream without finishing; the text you received is incomplete, so retry. `policy.response_too_large` means the stream passed the gateway response cap (JANUS_MAX_RESPONSE_BYTES); ask for a shorter answer. A non-streaming answer larger than the cap is delivered in full, with its tokens estimated from its size. `policy.security_blocked` means a guardrail withheld the rest. `policy.quota_exceeded` means a hard-kill quota ran out mid-answer.',
          'If there is no error frame at all, check your own client and proxies for read timeouts shorter than the answer takes.',
          '`request.stopped` (499) — the request was stopped before it finished: someone pressed Stop in Chat, or the app closed the connection. The request log shows it as Stopped. It is not an error and does not count toward error rates; tokens generated before the stop are billed.',
        ],
      },
      {
        heading: 'I got a 400, 404, 409 or 413',
        body: [
          '`invalid_request_error` — the body was malformed or a required field such as model was missing (400); the body is too large (413: more than 64 KB for sign-in and account requests, or more than the provider adapter can rewrite); or an admin change conflicts with things that depend on it (409). The message and param field say what to fix.',
          '`not_found_error` (404) — the path or the item does not exist, or is not visible to you. For model calls the base URL must end in /v1.',
        ],
      },
      {
        heading: 'Administrators: I got a 402, or a 503 license.node_limit',
        body: [
          '`license.required` — creating something new needs a valid license; existing configuration keeps running. Install or renew the key under Administration → Settings → License & updates.',
          '`license.feature_not_licensed` — the feature is not in the installed edition. Install a key that includes it, or leave it off.',
          '`license.seats_exhausted` — every licensed seat is in use, so a new Janus account cannot be added or a disabled one turned back on. Free a seat by disabling an account, or add seats to the key.',
          '`license.node_limit` (503) — this gateway replica is over the license node limit and has stopped serving. Scale down to the licensed node count, or install a key with more nodes; see Licensing → Nodes and high availability.',
        ],
      },
      {
        heading: 'Administrators: a change answered 500 audit.write_failed',
        body: [
          '`audit.write_failed` — the gateway runs the STIG profile, which saves an administrative change only together with its audit record. The audit record could not be written, so the change was not saved. Fix the database (disk space, permissions, connectivity) and try again.',
        ],
      },
      {
        heading: 'My model is missing from /v1/models',
        body: [
          'Either the model is not enabled, or you hold no grant for it. Both are administrator actions. A model that has never been priced cannot be enabled at all — an administrator must save a rate card first ($0 rates are allowed for self-hosted models).',
        ],
      },
      {
        heading: 'A model is slow',
        body: [
          'The Models page shows each model’s typical speed (tokens per second over the last 7 days) and how busy it is (jobs per day, with a trend arrow). Pick a faster model for interactive work. A long wait before the first word usually means a long prompt or a busy server rather than a slow model.',
        ],
      },
      {
        heading: 'My dashboard shows zero',
        body: [
          'Metering is written just after the response is delivered, so allow a few seconds. Confirm the time range covers the request. If the call was refused before reaching a provider, it is still recorded, but with zero tokens and its error code set.',
        ],
      },
      {
        heading: 'I am burning quota faster than expected',
        body: [
          'Open the request log and look at token_accounting_method. Requests marked “estimated from byte count” were priced from the generated text because the provider reported no usage block, or not its final one — most often on a stream that was stopped or that the provider cut off. Cached input tokens are also counted in tokens_in.',
        ],
      },
    ],
  },
  {
    slug: 'reference/api',
    title: 'API reference',
    summary: 'The three API surfaces, how to authenticate against each, and the machine-readable OpenAPI 3.1 description.',
    group: 'Reference',
    sections: [
      {
        heading: 'Download the OpenAPI description',
        body: [
          'Every endpoint, parameter, and error envelope is described in an OpenAPI 3.1 document served by this gateway at /openapi.json. Because it ships inside the binary, it always matches the running build. Import it into Postman, Insomnia, or a code generator:',
        ],
        code: {
          language: 'bash',
          code: 'curl -O ${JANUS_PUBLIC_URL}/openapi.json',
        },
      },
      {
        heading: 'The three surfaces',
        body: [
          'Proxy — PUBLIC_URL/v1/* speaks the OpenAI API and authenticates with a bearer token from the API Tokens page. This is the base URL to configure in SDKs. See “Proxy endpoints” for details.',
          'Application — /api/v1/* serves the web UI: profile, tokens, request log, dashboards, and the team-lead quota endpoints. It authenticates with the browser session cookie or a personal API token (service tokens are refused). Mutating calls made with the session cookie must echo the janus_csrf cookie value in the X-Janus-CSRF header; calls made with a token need no CSRF header.',
          'Admin — /api/v1/admin/* requires the admin role, with a browser session or an administrator’s personal API token. Every mutation is audit-logged with actor and before/after values.',
          'Outside these three: POST /v1/decisions, /v1/systemone and /api/alpha/decisions call decision models with the same bearer token as the proxy. /scim/v2/* takes a SCIM provisioning token from Administration → Settings → Sign-in & provisioning. /auth/* handles sign-in. /healthz (liveness) and /readyz (readiness: database; an identity-provider outage only marks it degraded) need no credentials. Prometheus /metrics needs none either, and is served only on its own port (JANUS_METRICS_ADDR, default :9464), never on the main one.',
        ],
      },
      {
        heading: 'Error envelope',
        body: [
          'Every error Janus itself returns uses the OpenAI-compatible error shape: an error object with message, type, code, and — where useful — param, reason, retry_after, reset_at, request_id, and docs_url, a link to the code’s entry in the error catalog. The catalog documents every code with its cause and fix. SCIM provisioning returns SCIM error bodies instead, and errors from a provider are passed through unchanged.',
        ],
        code: {
          language: 'json',
          code: '{\n  "error": {\n    "message": "Quota exceeded: 1,000,000 input tokens per day.",\n    "type": "rate_limit_error",\n    "code": "policy.quota_exceeded",\n    "reset_at": "2025-01-02T00:00:00Z",\n    "request_id": "req_8f3a"\n  }\n}',
        },
      },
    ],
  },
  {
    slug: 'reference/proxy-endpoints',
    title: 'Proxy endpoints',
    summary: 'Per-endpoint reference for the OpenAI-compatible surface at PUBLIC_URL/v1.',
    group: 'Reference',
    sections: [
      {
        heading: 'POST /v1/chat/completions',
        body: [
          'The primary endpoint. For OpenAI-compatible upstreams the body is forwarded as sent, with a few exceptions: a display name in model is replaced by the model’s native name, streaming requests get stream_options.include_usage so usage can be metered, and Security Gateway redactions or router instructions are applied when configured. Requests to other providers (Anthropic, Gemini, Bedrock) are translated, and so are their responses. A field Claude or Gemini cannot serve is refused with 400 naming it (for example n above 1 on Claude). A JSON schema in response_format is enforced by Claude 4.5 and later when the schema stays inside what Claude supports (every object needs additionalProperties: false; no minimum, oneOf or recursion; minLength and maxLength are accepted but not enforced); otherwise the schema is given to the model as an instruction, so check the answer. When Claude also searches the web or runs another tool of its own, content holds only the JSON: what Claude wrote before it comes as reasoning_content, and a streamed answer sends the JSON in one piece at the end. strict on a function tool is passed on to Claude 4.5 and later under the same rules (for up to 20 tools); a tool that does not meet them is sent without it. finish_reason is length for every answer that is not finished, also when it holds tool calls or the provider gave up on it; when Google gives up, message.refusal says why. Set stream:true for server-sent events — frames are relayed as they arrive and usage is read from the final frame.',
          'Successful buffered (non-streaming) responses carry X-Janus-Cost-USD with the cost attributed to the call — the provider’s own quote when it sends one, otherwise the model’s current rate card — and X-Janus-Token-Accounting naming how the figures were obtained (upstream_reported, upstream_reported_cost, request_measured, measured_unpriced, billed_on_result, byte_count_fallback, unmetered_modality). Streaming responses do not carry these headers — the cost is only known once the final frame has arrived — but the call is metered identically and appears in the request log and dashboards. Calls billed to a personal subscription report a cost of 0, and error responses are recorded as not_billable.',
          'Throughput is returned too. When the provider measures it (Groq, llama.cpp, Ollama) the gateway forwards it as X-Janus-Tokens-In-Per-Second and X-Janus-Tokens-Out-Per-Second with X-Janus-Throughput-Source: upstream. When it does not, the gateway derives it from the token counts and its own clock and returns it under DIFFERENT names — X-Janus-Calculated-Tokens-In-Per-Second and X-Janus-Calculated-Tokens-Out-Per-Second with X-Janus-Throughput-Source: calculated — so a network-inclusive estimate can never be mistaken for a provider measurement. On streams the same fields arrive as HTTP trailers after the final frame (prompt throughput uses time-to-first-byte as its window, generation throughput the remainder; when a reply arrives in one burst, both use the whole call). Input throughput counts only the prompt the provider actually processed: tokens served from its prompt cache are excluded (and cache writes included), so a mostly-cached request reports the model’s real prefill speed rather than a multiple of it.',
        ],
        code: {
          language: 'bash',
          code: 'curl ${JANUS_PUBLIC_URL}/v1/chat/completions \\\n  -H "Authorization: Bearer $JANUS_TOKEN" \\\n  -H "Content-Type: application/json" \\\n  -d \'{"model": "gpt-4o-mini", "messages": [{"role": "user", "content": "Hello"}]}\'',
        },
      },
      {
        heading: 'POST /v1/completions and POST /v1/embeddings',
        body: [
          'Legacy completions and embeddings work the same way: the same forwarding, grant and quota checks on the model, full metering. Embedding requests are recorded with the embedding modality so dashboards can separate them from chat.',
        ],
      },
      {
        heading: 'GET /v1/models',
        body: [
          'Returns the OpenAI-shaped model list filtered to what your token may use. A model appears only when it is enabled and covered by a grant that matches you (outside local-only mode, a model cannot be enabled until it has a rate card). If a model you expect is missing, ask an administrator for a grant.',
          'The list also includes managed models, your connected personal subscriptions, and decision models (marked kind: decision, with the endpoints that serve them). Each entry has a janus object with the upstream, modalities, price per million tokens, how you were granted it, and the native model name. Models blocked for a child account by Child Safety are left out.',
        ],
      },
      {
        heading: 'Everything else under /v1',
        body: [
          'Janus forwards the inference endpoints it knows (chat completions, completions, Responses, Messages, embeddings, images, audio, moderations, and rerank, score, pooling, classify and tokenize on self-hosted engines) and the stored-object endpoints below. Any other path under /v1 is answered with 404 and is not sent to the provider. Forwarded inference requests are metered by modality; reading, listing, uploading and deleting stored objects is recorded in the request log but not billed. When the provider quotes the cost of the call (xAI, OpenRouter, Requesty, Perplexity, DeepInfra, a LiteLLM proxy) that exact figure is the cost. When a TEXT-shaped response returns no usage block, tokens are estimated from byte counts and the request log marks the accounting method byte_count_fallback. The estimate of the prompt counts its text; a file or picture sent inside the request counts as about 1,000 tokens, whatever its size. A stream that ends before the provider’s final count keeps what the provider did report and adds an estimate of the text streamed since. Media responses (audio, images, video) are never byte-estimated — a 30 KB MP3 is not 7,680 tokens. Speech is measured in characters, images by count and video in seconds, and priced with the model’s price lines (request_measured, or measured_unpriced when the model has no line for the unit). A media response that carries no usage and cannot be measured is recorded with zero tokens and zero cost under unmetered_modality, logged as a configuration gap, and counted in janus_unmetered_requests_total. Streamed TTS (stream_format: sse) reports exact usage on its final frame and is metered normally.',
          'This includes /v1/responses and /v1/messages (Anthropic Messages), which get the same policy, routing and metering as chat completions.',
          'Gemini CLI names its main model with a -customtools suffix (for example gemini-3.1-pro-preview-customtools). When no model of that exact name is in the catalog, Janus serves the model without the suffix, under the same grant check; a model an administrator added under the suffixed name is used as is.',
          'Stored objects. Everyone who uses an upstream shares its provider key, so the provider cannot tell callers apart. Janus records who created each video job, file, upload, stored response, conversation, vector store, batch and fine-tuning job, and only that person (or service token) can read, download, change, delete, list or refer to it afterwards; every token of the same person shares their objects. Anyone else, and any object that was not created through Janus, gets 404. Lists show only your own objects, so a page can come back short or empty. A request that refers to an object (file_id, previous_response_id, vector_store_ids, conversation) must own it. In a request body over 32 MB, put these fields before the large content: one that comes later cannot be checked in time and is refused with 400. Calls on an object are routed by the object itself, so GET /v1/videos/{id} needs no model; a call that creates an object from a body with no model in it (POST /v1/files, POST /v1/vector_stores) names a model you are granted at the provider you want in the X-Janus-Model header or a ?model= query parameter. Removing your grant on the model removes access to the objects made with it. With a personal subscription (my/…) the objects are in your own provider account and these ownership rules do not apply.',
          'Batch jobs (/v1/batches). Upload the input file with purpose batch, then create the batch; it runs at the provider that holds the file. Before a batch is sent, Janus reads the file and holds every line to the rules of an ordinary request: it must call the batch\u2019s endpoint (chat completions, completions, Responses, embeddings or moderations), name a model you are granted by its own name at that provider (not a display name or a managed model), and refer only to your own files. The Security Gateway reads each line as it would read the request it holds: a match of a secrets, personal-data or term check in block or redact mode refuses the batch and names the line (the file cannot be rewritten), and an observe match is recorded on the request that created the batch. A batch is refused when Child Safety covers you, or when a prompt-injection or content-safety check in block mode applies to a model it uses: those checks judge each message as it is sent, and the requests inside a batch are sent later. In observe mode those two checks do not judge batch lines. The batch is metered when it ends: Janus reads its output and records one usage entry per model at the batch price (half the rate card) against you and your quotas, so spend from a batch appears after it finishes, not when you start it. Output and error files belong to you.',
          'Fine-tuning jobs (/v1/fine_tuning/jobs). The model must be granted to you and the training and validation files must be yours. When the job ends Janus records the tokens trained; the rate card has no training price, so the cost is recorded as unknown. The tuned model reaches people like any other model: an administrator enables and grants it after discovery finds it.',
          'Not available through Janus: the Assistants API (assistants, threads, runs; shut down by OpenAI), realtime sessions over WebRTC or SIP and their client secrets (WebSocket voice calls work, see Live voice calls), provider containers, evals, stored chat completions, fine-tuning checkpoint permissions, and provider account administration.',
        ],
      },
      {
        heading: 'Gemini API: /v1beta/models',
        body: [
          'Janus serves Google\u2019s Gemini API for Gemini CLI and the google-genai SDKs: POST /v1beta/models/{model}:generateContent, :streamGenerateContent (with ?alt=sse for server-sent events, otherwise Google\u2019s streamed JSON array) and :countTokens, and GET /v1beta/models and /v1beta/models/{model}, which list the chat models you are granted. /v1alpha is accepted as the same API. Send your Janus token as x-goog-api-key (what GEMINI_API_KEY sets), as a ?key= parameter or as Authorization: Bearer; Janus removes it before anything is forwarded.',
          'The model in the path goes through the same checks as on /v1: grants, rules, rate limits, quotas, routing, managed models, the Security Gateway (prompt and reply), Child Safety and metering. A model on a Google Gemini upstream gets the request exactly as sent, so thinking settings and thought signatures reach Google unchanged, and usage is read from usageMetadata. A model on any other provider is translated: contents, systemInstruction, function declarations and calls, toolConfig and generationConfig (in Google’s camelCase or snake_case spelling) become a chat completion, and the reply, streamed or not, comes back as a GenerateContentResponse. For such models Google\u2019s built-in tools (googleSearch, codeExecution, urlContext) are refused with 400, thinkingConfig is not passed on (the model\u2019s default applies), and countTokens is an estimate (a quarter of the characters) that is recorded but never billed.',
          'A Security Gateway redact rule rewrites the text inside the Gemini request, as it does on /v1. Every refusal comes back in Google\u2019s error shape ({"error": {"code", "message", "status"}}), with Janus\u2019s error code and the request ID in an ErrorInfo detail. Other Gemini API methods (files, cached contents, embeddings, tuned models) are not offered and answer 404.',
        ],
        code: {
          language: 'bash',
          code: 'curl "${JANUS_PUBLIC_URL}/v1beta/models/gemini-2.5-flash:generateContent" \\\n  -H "x-goog-api-key: $JANUS_API_KEY" \\\n  -H "Content-Type: application/json" \\\n  -d \'{"contents": [{"role": "user", "parts": [{"text": "Hello"}]}]}\'',
        },
      },
      {
        heading: 'POST /v1/decisions, /v1/systemone, /api/alpha/decisions',
        body: [
          'Call a decision model in the OpenAI Decisions format (/v1/decisions) or the System One format (the other two). Any decision model can be reached from any of the three: when the model speaks the other format, Janus translates both ways and says so in X-Janus-Decision-Translated; X-Janus-Decision-Dialect names the format the model was called in. Grants, policy rules, rate limits, the Security Gateway, quotas and metering apply as for chat.',
        ],
      },
      {
        heading: 'Other headers',
        body: [
          'Responses also carry X-Janus-Request-ID (quote it when reporting a problem); X-Janus-Route, X-Janus-Route-Reason and X-Janus-Route-Model when an auto-router chose the model; X-Janus-Fallback-Reason when a managed model was served by its fallback; X-Janus-Security-Action and X-Janus-Redactions when the Security Gateway observed or redacted the request; and X-Janus-Reasoning-Adjusted when Janus changed the requested reasoning effort to fit the model.',
          'Callers can label requests for reports with X-Janus-Project and X-Janus-Cost-Center, and name the calling application with X-Janus-Agent (X-OpenRouter-Title and X-Title are honored too). Without one of those, Janus names the coding tools it recognizes from their own User-Agent (and Codex\u2019s originator header): claude-code, codex, gemini-cli, grok, qwen-code, opencode and mistral-vibe, the same names the inspecting proxy uses.',
        ],
      },
    ],
  },
  {
    slug: 'reference/environment',
    title: 'Environment variables',
    summary: 'Every configuration variable the gateway reads, with defaults and constraints.',
    group: 'Reference',
    sections: [
      {
        heading: 'Required',
        body: [
          'True/false variables take true or false (1, yes, on, 0, no and off also work). Janus does not start when one that protects the deployment holds anything else, and names it: JANUS_OFFLINE, JANUS_STIG_PROFILE, JANUS_TLS_REQUIRE, JANUS_TLS_SELF_SIGNED, JANUS_TRUST_DOD_ROOTS, JANUS_COOKIE_SECURE, JANUS_UPDATE_CHECK, JANUS_PRICE_CATALOG_REQUIRE_SIGNATURE, JANUS_DEV_AUTH and JANUS_DEV_AUTH_ALLOW_UNSAFE.',
          'JANUS_ENCRYPTION_KEY is the only required variable — 32 bytes, given as 64 hex characters (openssl rand -hex 32) or base64, used to encrypt upstream credentials at rest; changing it orphans stored credentials.',
          'JANUS_PUBLIC_URL (default http://localhost:8080) — the externally reachable URL; set it for any deployment reached from another machine. It forms the OIDC redirect URI and the SDK base URL shown in the UI.',
        ],
      },
      {
        heading: 'Database',
        body: [
          'JANUS_DATABASE_URL — postgres:// (or postgresql://) for production, or sqlite:///absolute/path.db for a single-node deployment. Optional: when unset, the gateway defaults to embedded SQLite at /data/janus.db (single-node evaluation mode) and logs a prominent startup warning. The Administration → Settings → System status page reports the backend and sanitized location in force.',
        ],
      },
      {
        heading: 'Identity',
        body: [
          'All identity variables are optional: without an identity provider Janus uses local accounts, and the first sign-in creates the administrator. JANUS_OIDC_PROVIDER_URL, JANUS_OIDC_CLIENT_ID and JANUS_OIDC_CLIENT_SECRET configure the identity provider; if the provider URL is set, the other two must be set too. JANUS_OIDC_EMAIL_CLAIM (default email), JANUS_OIDC_NAME_CLAIM (name) and JANUS_OIDC_GROUPS_CLAIM (groups) override claim names for non-standard providers; JANUS_OIDC_SCOPES (default openid,profile,email,groups) sets the requested scopes. JANUS_BOOTSTRAP_ADMIN_EMAILS grants the admin role on first sign-in (sticky). JANUS_ADMIN_GROUPS — a comma- or space-separated list of IdP group names, matched case-insensitively against the groups claim on every sign-in — grants the admin capability while membership lasts; leaving the group in the identity provider revokes it at the next sign-in, and removing someone from the group in Janus or through SCIM, or removing the group from an admin-group list, revokes it at once. Administrators can add more admin groups under Administration → People → Groups; both lists apply.',
          'JANUS_DEV_AUTH enables the local evaluation sign-in (no identity provider, any email). The gateway refuses to boot with it when JANUS_ENV=production is set explicitly (an unset JANUS_ENV does not count, so the local quick start works) or the public URL is not loopback; JANUS_DEV_AUTH_ALLOW_UNSAFE=true overrides that refusal for isolated demos only.',
        ],
      },
      {
        heading: 'Serving and sessions',
        body: [
          'JANUS_LISTEN_ADDR (default :8080), JANUS_METRICS_ADDR (default :9464; the separate port that serves Prometheus metrics, off to disable), JANUS_CONTENT_SECURITY_POLICY (report-only, enforce or off; see Observability), JANUS_TLS_CERT_PATH / JANUS_TLS_KEY_PATH for direct TLS with an issued certificate (set both or neither; re-read when they change), JANUS_TLS_SELF_SIGNED=true for a self-signed listener certificate Janus generates and stores (temporary; names JANUS_TLS_SELF_SIGNED_NAMES, lifetime JANUS_TLS_SELF_SIGNED_DAYS), JANUS_TLS_REQUIRE=true to refuse to start without serving TLS itself, JANUS_COOKIE_SECURE to force secure cookies (default: on when the public URL is https), JANUS_TRUSTED_PROXIES as a comma- or space-separated list of IP addresses or CIDR blocks gating X-Forwarded-For. List every proxy between the caller and Janus: the header is read from the right, and the first address that is not in the list is taken as the caller, because anything before it could have been written by the caller. An entry may carry a port (203.0.113.7:51234) or an IPv6 address in brackets. Outbound trust store (every outbound TLS connection): JANUS_CA_BUNDLE (a PEM file), JANUS_CA_DIR (a directory of .pem/.crt/.cer files, rescanned every 30 seconds), JANUS_TRUST_DOD_ROOTS (the built-in DoD PKI root CAs; default on in the FIPS edition, off otherwise), plus certificates uploaded under Administration → Settings → Certificates. Outbound calls honor the standard HTTPS_PROXY, HTTP_PROXY and NO_PROXY variables.',
          'JANUS_SESSION_TTL_HOURS (default 24) and JANUS_SESSION_IDLE_TIMEOUT_HOURS (default 4) bound browser sessions.',
          'Shutdown (SIGTERM) runs in three steps. First, /readyz answers 503 with "draining": true (liveness /healthz stays 200) while the gateway keeps serving for JANUS_SHUTDOWN_DELAY (default 0, which skips this step). Then the listener closes and in-flight requests, streams included, and Janus Chat replies being written, also those whose page is closed or follows them through another replica, get up to JANUS_SHUTDOWN_GRACE (default 30s) to finish. A Chat reply still being written after that keeps its text and is marked as interrupted; the model is told so with the next message, so a person can ask it to go on. Last, the usage and quota writers get what is left of the grace period, but at least 5 seconds. Queued alerts and forwarded audit records are sent after that, with at least 3 seconds more. A stream still open when the grace period ends is stopped at that point: the client receives what was generated so far followed by an in-band error (type server_error, saying the replica is shutting down), and its usage record is written with the tokens relayed so far, so nothing is left unmetered. Both variables take a duration such as 10s or 1m30s, or a number of seconds. The delay can be at most 5m, and the grace must be more than 0 and at most 1h. On Kubernetes with more than one replica, set JANUS_SHUTDOWN_DELAY to about 5 to 10 seconds: the Service endpoints and the ingress take a few seconds to stop sending to a terminating pod, and without the delay those requests reach a closed port (502 or connection reset). While draining, responses also carry Connection: close so keep-alive clients reconnect to another replica, and a second SIGTERM or Ctrl-C ends the delay early. Set terminationGracePeriodSeconds above delay + grace + 8 s plus a margin, for example 50 for a 10s delay and the 30s grace. Do not also add a preStop sleep, because Kubernetes counts it against the same period and sends SIGTERM only after it ends. Docker kills a container 10 seconds after asking it to stop, which cuts off running answers and loses their usage records: the Compose file waits 45 seconds instead (JANUS_STOP_GRACE_PERIOD in .env), and a plain container needs docker run --stop-timeout 45. Raise both when you raise the grace. Behind a load balancer that health-checks /readyz itself, make the delay at least its check interval times its unhealthy threshold.',
          'Inspecting proxy (preview): JANUS_INSPECT_PROXY_ADDR (default empty, which turns it off; for example :3128) opens an HTTP CONNECT listener that people set as HTTPS_PROXY, using their Janus API key as the proxy password. JANUS_INSPECT_PROXY_CA_CERT and JANUS_INSPECT_PROXY_CA_KEY (PEM files, required when the proxy is on) are the intermediate CA that signs the per-host certificates; clients must trust it, for example with NODE_EXTRA_CA_CERTS or SSL_CERT_FILE. JANUS_INSPECT_PROXY_HOSTS (comma-separated; default api.anthropic.com, api.openai.com, chatgpt.com, generativelanguage.googleapis.com, cloudcode-pa.googleapis.com, api.x.ai, api.mistral.ai; *.example.com matches subdomains) lists the hosts whose traffic is decrypted, relayed unchanged and recorded. JANUS_INSPECT_PROXY_UNKNOWN_HOSTS (tunnel, the default, or deny) decides what happens to every other host: tunnel passes it through without decryption, deny refuses it. Only port 443 and public addresses are reached. Each recognized model request (Anthropic Messages, OpenAI Chat Completions and Responses, the Codex backend, Gemini and Code Assist generateContent) is checked against the Security Gateway policies that apply to the person (organization, their groups, their service token) before it is sent; a redact rule blocks here, because the proxy never changes a request. A blocked request gets an error in the tool’s own format (“Blocked by Janus: …”; status 451 for Anthropic clients and 400 for OpenAI clients, the statuses Claude Code and Codex show once without retrying or asking to sign in again, and 403 for Google clients), never reaches the provider, and is listed under Security → Violations as found through the inspecting proxy. Other calls on those hosts (model lists, token counts, telemetry) are relayed without a check. Administration → People → Groups sets, per group, whether subscription AI tools are allowed through the proxy at all: a person in any group set to Block, and every child Child Safety covers (whatever their groups say), has every request on those hosts refused before it reaches the provider, with a message pointing them to Janus Chat and to the Quick start for using a Janus API key instead. The refusal is recorded with the reason subscription_tools_blocked or child_safety. Service tokens are not affected. JANUS_INSPECT_PROXY_FAIL_MODE (closed, the default, or open) decides a request whose policy check fails or times out: closed blocks it (“policy check unavailable”), open forwards it and records the decision as error. The same setting decides a built-in tool check (Claude Code, Codex, Gemini CLI, Cursor and Copilot CLI hooks at /api/v1/hooks/…) whose policy check fails: closed stops the step, open lets it through. JANUS_INSPECT_PROXY_CA_ROOT (optional PEM file) is the root CA that signed the intermediate: the certificate people install, handed out without sign-in at /inspect-proxy/ca.pem; at startup Janus warns (and still starts) when it does not sign the intermediate or is unset, because Node tools need the root. JANUS_INSPECT_PROXY_PUBLIC_ADDR (host:port, for example janus-proxy.example.com:3128) is the address people put in HTTPS_PROXY; by default the host of JANUS_PUBLIC_URL with the port of JANUS_INSPECT_PROXY_ADDR. Administration → Safety & Security → AI subscription tools shows all of these read-only; see the guide Subscription tools via the inspecting proxy.',
        ],
      },
      {
        heading: 'Proxy behavior and retention',
        body: [
          'JANUS_UPSTREAM_CONNECT_TIMEOUT_SECONDS (default 10), JANUS_UPSTREAM_TTFB_TIMEOUT_SECONDS (30), and JANUS_UPSTREAM_TOTAL_TIMEOUT_SECONDS (600) set the default bound for each hop. An administrator can override any of them at runtime from Administration → Settings → General → Upstream timeouts (PATCH /api/v1/admin/system/upstream-timeouts): the override is stored in the database, survives restarts, applies to the next request on every replica without a redeploy, and is audit-logged. Raise the time-to-first-byte bound when a busy provider queues requests and callers see 503s. A streamed reply is timed out on silence, not on its total length. The same limits apply when Janus resends a request it fitted to a model’s limits. JANUS_MAX_RESPONSE_BYTES (default 104857600, 100 MiB) caps buffered responses. JANUS_DISCOVERY_INTERVAL_MINUTES (default 2) sets the model-discovery cadence — each run also records whether every upstream is reachable, so it doubles as the availability probe — and an administrator can override it at runtime from Administration → Settings → General → Model discovery (PATCH /api/v1/admin/system/discovery-interval), stored in the database, applied immediately without a restart, and audit-logged.',
          'JANUS_DB_MAX_CONNS (default 25) caps each replica\u2019s PostgreSQL connection pool. Keep replicas \u00d7 this value well under the database\u2019s max_connections, with headroom for maintenance tools: when the database runs out of connections, requests fail.',
          'JANUS_DB_CONNECT_TIMEOUT (default 5s; a duration such as 5s or a number of seconds, from 1s to 2m) bounds each new PostgreSQL connection attempt, TLS and sign-in included. A connect_timeout in JANUS_DATABASE_URL or PGCONNECT_TIMEOUT takes precedence. Without a bound, a connection opened toward a primary that has just crashed waits about two minutes for the operating system to give up, and every replica fails /readyz meanwhile; with it, the gateway reaches the new primary seconds after a CloudNativePG or Patroni failover. Janus also turns on TCP keepalives (first probe after 10 s idle, then every 5 s, 3 probes) and, on Linux, a 15-second TCP user timeout, so pooled connections to a vanished primary are dropped in seconds rather than minutes, and it retires connections idle for 5 minutes.',
          'While the database cannot be reached (a primary switchover or failover), API tokens, service tokens and browser sessions that cannot be checked get 503 with Retry-After: 2 and error type server_error, never 401 or a sign-in prompt: only a token that is unknown, revoked or expired is refused with 401. A token this replica verified against the database in the last 30 seconds keeps working during the outage; a token revoked in that window stops working as soon as the database answers again. The same holds for the rest of the request: the caller\u2019s group and team membership as the database last confirmed it (within 30 seconds) and the configuration the gateway caches (policy rules, model names and the models they resolve to, rate cards, grants, quota rules; up to 30 seconds past their cache lifetime, even if model discovery refreshed the catalog just before the outage) and the team grants and report classification it last read (within 30 seconds) are used while the database is unreachable, so a caller who was active just before the outage keeps working. A change an administrator made on this replica is never undone this way; one made on another replica in the last few seconds before the outage can take up to 30 seconds longer to apply. Anything that cannot be decided that way gets the same 503 with Retry-After: 2, never a 500. Quotas still fail closed: a request whose quota usage cannot be read is refused with that 503, never let through. After a connection attempt runs into JANUS_DB_CONNECT_TIMEOUT, new connection attempts fail at once for 2 seconds instead of each request waiting out the timeout again, so requests that can\u2019t be served are answered in milliseconds, not after a client-side timeout. Background jobs that cannot reach the database try again on their own schedule (model discovery after 30 seconds) rather than in a loop.',
          'Usage records survive a PostgreSQL restart or primary switchover (CloudNativePG, Patroni, a managed database failover). A usage write that fails because the connection was lost, refused or timed out (including JANUS_DB_CONNECT_TIMEOUT), because the server is shutting down or starting (SQLSTATE 57P01, 57P02, 57P03, class 08), because it ran into too many connections (53300), or because it reached a primary that was just made read-only (25006) is retried with a short backoff (0.1 s, 0.25 s, 0.5 s, 1 s, then every 2 s) for up to 45 seconds per record, longer than a CloudNativePG failover after a crashed primary (about 20 seconds). During a graceful shutdown, the writes still pending get what is left of JANUS_SHUTDOWN_GRACE, and at least 5 seconds, not the full 45: a database outage that is still going on when a replica finishes shutting down can lose those records. Raise JANUS_SHUTDOWN_GRACE (and terminationGracePeriodSeconds with it) if replicas and the database are often restarted together. Constraint and data errors are not retried. A retry never counts a request twice: each record keeps the ID it was given before the first attempt and retries insert it only if it is not already there, so a write whose commit reached the database just before the connection dropped is recognized, not repeated. Requests still fail while no primary accepts writes, because the quota check needs the database.',
          'JANUS_PERFORMANCE_MODE (default false; Business edition) raises the request rate one replica can meter. Usage records are written in batches every 100 ms and committed without waiting for the database\u2019s disk flush. The trade: a database crash can lose about the last 0.5 s of usage records, and a replica that is killed without a graceful shutdown (out of memory, SIGKILL) can lose up to 100 ms of them. A graceful shutdown or rollout loses nothing. Quota counters trail by at most one batch. The mode is decided at startup: without a valid Business or Enterprise license the gateway logs why and runs normally, and Administration \u2192 Settings \u2192 System status shows the mode in force. Leave it off unless one replica is approaching its request ceiling (several hundred requests per second); adding replicas is the other answer.',
          'An upgrade changes the database before the new replica answers. With millions of requests in the log this can take minutes, most of all on SQLite. On PostgreSQL the replicas that still serve are not held up: the upgrade waits for a table in use for a moment at a time and tries again, and logs “database migration is waiting for a table that is in use” when that takes long. Large indexes are built after the start, in the background; pages can be slower until they are there. The Helm chart gives a new version 30 minutes to start (startupProbe). If you run Janus another way, do not let a health check restart it earlier. After a restart it goes on with the step it was at.',
          'Usage figures on console lists and dashboards come from hourly totals that each replica\u2019s background job keeps up to date about once a minute (one replica at a time), combined with the last few minutes of the request log, so they always match the request log exactly and stay fast however much history the gateway holds. Purging usage and moving a token\u2019s history to another team update the totals in the same step. After an upgrade the first start fills them from existing history in the background, at roughly 4 seconds per million requests.',
          'JANUS_USAGE_RETENTION_DAYS (default 365) and JANUS_AUDIT_RETENTION_DAYS (730) control purging, run daily at JANUS_PURGE_JOB_TIME_UTC (default 02:00). Both must be at least 1: Janus does not start with 0 or a negative number, because that would delete the whole log. To keep records longer, set a larger number. Janus also does not start with a purge time that is not a time of day (HH:MM, 24-hour), a JANUS_SMTP_PORT outside 1 to 65535, or a JANUS_MAX_RESPONSE_BYTES below 1. Keep usage retention at least as long as your longest rolling quota window; a quota with a longer window is refused. JANUS_QUOTA_CHECKPOINT_INTERVAL_HOURS (default 24) bounds quota-counter recovery time. JANUS_REPORT_RUN_TIMEOUT (default 10m) is the longest one report run may take; the worker renews its claim every 15 s and hands an unfinished report back to the queue when a replica shuts down. JANUS_REPORT_WORKERS (default 1) is how many reports one replica runs at once; 0 keeps a replica out of report work (for a separate reports Deployment). JANUS_REPORT_MAX_CONCURRENT (default 2) caps running reports across all replicas, and JANUS_REPORT_SCHEDULE_SLOTS (default 1) is how many of those slots scheduled reports may take first; at least one slot always stays for reports people start by hand. JANUS_REPORT_EXECUTOR (default planner) runs reports in resumable time-window chunks with progress; single runs each report as one query (the earlier behavior, for rollback). JANUS_REPORT_EXPORT_TTL (default 720h, 30 days) is how long prepared report downloads are kept, never longer than their run’s result. Unless GOMEMLIMIT is set, Janus sets the Go memory limit to 85% of the container memory limit. JANUS_SMTP_HOST/PORT/USER/PASSWORD/FROM configure email for alerts and scheduled report delivery (port defaults to 587, sender to janus@localhost; the sender may be a bare address or Name <address>); see Operating Janus → Email. JANUS_ENV (default production) labels the deployment; JANUS_LOG_LEVEL (default info) is debug, info, warn, or error.',
        ],
      },
      {
        heading: 'Chat and files',
        body: [
          'Janus Chat is turned on and off in Administration → Chat, not by an environment variable. JANUS_CHAT_PREVIEW was removed in 2026.11.2: it is ignored, and Janus logs a warning at startup while it is still set. JANUS_CHAT_AUTO_TITLE (default true) is the starting point for chat naming until an administrator chooses in Administration → Chat → Tools → Chat names. Each naming call is metered and shows in the request log as janus-chat-title. JANUS_CHAT_MAX_UPLOAD_BYTES (default 20 MiB) caps one chat attachment; the smaller of this and the storage cap applies. JANUS_CHAT_SEARCH_SEARXNG_URL (unset) points at a SearXNG instance, such as http://searxng:8080, and turns Chat web search on with it once at startup; later admin changes stick.',
          'JANUS_STORAGE_MODE (database or s3; unset lets Administration → Settings → General → File storage decide) fixes where chat attachments and troubleshooting captures are stored. With s3, JANUS_S3_ENDPOINT, JANUS_S3_BUCKET, JANUS_S3_ACCESS_KEY_ID and JANUS_S3_SECRET_ACCESS_KEY are required; JANUS_S3_REGION (default us-east-1), JANUS_S3_PATH_STYLE (default false), JANUS_S3_PREFIX (key prefix) and JANUS_S3_CA_FILE (PEM file of extra CAs for the endpoint) are optional. JANUS_STORAGE_MAX_OBJECT_BYTES (default 25 MiB) caps one stored file.',
        ],
      },
      {
        heading: 'Licensing and updates',
        body: [
          'JANUS_LICENSE_FILE (unset) — path to a license key file; when present it takes precedence over a key installed from the UI. JANUS_LICENSE_SYNC (unset: the UI decides) pins automatic license renewal and sync on or off, and JANUS_LICENSE_SYNC_TOKEN pins its sync token. JANUS_UPDATE_CHECK (default false) turns on the daily check for a newer release. JANUS_OFFLINE (default false) declares an air-gapped deployment: no update check, no license sync, and no personal subscriptions.',
        ],
      },
      {
        heading: 'Telemetry',
        body: [
          'OTEL_EXPORTER_OTLP_ENDPOINT (or the alias JANUS_OTEL_EXPORTER_OTLP_ENDPOINT; unset means no OTLP export, /metrics only) sends traces and metrics to an OpenTelemetry collector. JANUS_OTEL_EXPORT_INTERVAL_SECONDS (default 30) sets how often.',
        ],
      },
      {
        heading: 'Other',
        body: [
          'JANUS_LOCAL_ONLY (default false) is for deployments with no billing: cost tracking is off, USD quotas stop applying and cannot be created, and all pricing is hidden in the UI and in Chat exports. Token, request and latency figures are unaffected.',
          'JANUS_TROUBLESHOOT_DIR (unset) lets troubleshooting sessions store captured bodies as files under that directory instead of in the database. JANUS_CONFIG_CACHE_TTL_SECONDS (default 5) is how long other replicas may serve model, grant, rule, quota rule, Security Gateway policy, Child Safety, router and rate-card settings — and classifier credentials and base URLs — before they see an admin change. Chat administration settings and quota counters refresh every 5 seconds and the file storage backend every 15 seconds, whatever this value is. A license change reaches a replica that serves no license page within an hour.',
          'JANUS_GITHUB_OAUTH_CLIENT_ID, JANUS_OPENAI_OAUTH_CLIENT_ID and JANUS_XAI_OAUTH_CLIENT_ID (unset: built-in IDs) replace the OAuth client IDs used to connect personal subscriptions. JANUS_BUILD_VERSION (default dev), JANUS_BUILD_SHA (unknown) and JANUS_BUILD_DATE are build details set by the image; leave them alone.',
        ],
      },
    ],
  },
  {
    slug: 'faq',
    title: 'FAQ',
    summary: 'Short answers to the questions new users and administrators ask first.',
    group: 'Reference',
    sections: [
      {
        heading: 'Which SDKs work with Janus?',
        body: [
          'Anything that speaks the OpenAI API: the official openai Python and JavaScript SDKs, LangChain, LiteLLM, continue.dev, and most IDE assistants. Point the SDK’s base URL at PUBLIC_URL/v1 and use a Janus token as the API key. No other change is needed.',
        ],
      },
      {
        heading: 'Does Janus store my prompts?',
        body: [
          'Not for API traffic: on /v1 calls only request metadata is recorded — who called which model, when, token counts, cost, latency, and status. There are three exceptions. Janus Chat keeps your conversations, encrypted, so you can return to them. A troubleshooting session that an administrator switches on captures the bodies of matching requests for a limited time. A Security Gateway violation keeps the matched text, encrypted, for review.',
        ],
      },
      {
        heading: 'Why does my bill differ from the provider’s invoice?',
        body: [
          'Janus attributes cost from resolved rate cards: admin overrides take priority over upstream metadata, then exact provider references. Discovery refreshes automatic prices; administrators can set per-field overrides with effective dates. If a rate card lags a provider price change, attribution drifts until the card is updated. Text responses where the provider returned no usage block are estimated from byte counts and marked as such in the log; media responses with no usage are recorded at zero and flagged as a metering gap. Calls on your own personal subscription are not charged to the organization.',
        ],
      },
      {
        heading: 'What happens when I hit a quota?',
        body: [
          'The request is refused with policy.quota_exceeded and a reset_at timestamp. By default an in-flight request is allowed to finish; hard-kill quotas cut streams immediately. Retrying before reset_at fails the same way.',
        ],
      },
      {
        heading: 'Can a team lead manage quotas?',
        body: [
          'Yes, if an administrator switches on “Team leads may edit quotas” for that team. The lead then manages that team’s quotas from the team page — scoped to that team only, and audit-logged like any admin change. Leads can manage who is on their team either way.',
        ],
      },
      {
        heading: 'Is a token tied to my account?',
        body: [
          'Yes. Every personal API token belongs to one person; its usage, grants, and quotas are that person’s. (Service tokens, which administrators create for unattended integrations, belong to no person.) Only the SHA-256 digest of a token is stored, so a lost token cannot be recovered — revoke it and create a new one.',
        ],
      },
    ],
  },
  {
    slug: 'changelog',
    title: 'Changelog',
    summary:
      'What changed in each release of this gateway. Generated at build time from the repository CHANGELOG.md, the authoritative copy of this history.',
    group: 'Reference',
    sections: CHANGELOG.flatMap((release) =>
      release.categories.map((category) => ({
        heading: `${release.version}${release.date ? ` (${release.date})` : ''} — ${category.name}`,
        body: category.items,
      })),
    ),
  },
  {
    slug: 'legal/notices',
    title: 'Third-party notices',
    summary: 'Attribution for the open-source software this product includes.',
    group: 'Reference',
    sections: [
      {
        heading: 'Backend (Go)',
        body: [
          'github.com/go-chi/chi/v5 — MIT. github.com/jackc/pgx/v5 — MIT. github.com/prometheus/client_golang — Apache-2.0. modernc.org/sqlite — BSD-3-Clause. golang.org/x/* — BSD-3-Clause.',
        ],
      },
      {
        heading: 'Frontend (npm)',
        body: [
          'react and react-dom — MIT. react-router-dom — MIT. @tanstack/react-query — MIT. vite and @vitejs/plugin-react — MIT. typescript — Apache-2.0. vitest — MIT.',
        ],
      },
      {
        heading: 'Full license texts',
        body: [
          'Each component remains under its own license. Full texts ship in each dependency’s source distribution: `go list -m all` enumerates the Go module graph, and `npm ls --all` under web/ enumerates the JavaScript tree. The repository’s NOTICE file is the authoritative copy of this attribution list.',
        ],
      },
    ],
  },
];

export function pageBySlug(slug: string): DocPage | undefined {
  return PAGES.find((page) => page.slug === slug);
}
