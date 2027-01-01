# Changelog

## [2027.1.1] — 2027-01-01

### Before you upgrade

- **Prices per request are billed from now on.** A price per request in a model's price list was shown but never charged. Every request the provider answers now costs it, beside the tokens or other units, and it counts toward spend quotas. Look through your price lists first. Costs already recorded stay as they are.
- **Recorded costs and quota use can rise for two more reasons.** The provider's fee for its own web search is now part of the recorded cost, in Chat and for API requests (OpenAI's $10 per 1,000 searches was missing). What Usage insights spends on labeling requests is now part of the organization's total.
- **The built-in price catalog is now 2027.1.1.1** (was 2026.11.16.1), with Google's prices of January 1, 2027. Models that follow it are billed at the new prices from the first start; prices you set yourself stay.
  - Higher: `gemini-3.6-flash`, `gemini-3.8-flash`, `gemini-3.8-flash-lite-tts`, `gemini-3.8-flash-tts`, `gemini-4-argon`, `gemini-4-carbon`, `openai/gpt-oss-120b` on Groq, `openai/gpt-oss-20b` on Groq, `openai/gpt-oss-safeguard-20b` on Groq, `gpt-5.6-sol`.
  - Lower: `zai-org/GLM-5.3` on Together.
  - Priced as their successor, where the provider sends them: `gemini-2.5-pro` as `gemini-3.8-flash`.
  - No longer in the catalog: `claude-sonnet-4-5-20250929`, `chatgpt-image-latest`, `gpt-5`, `gpt-5-mini`, `gpt-5-nano`, `gpt-5-pro`, `gpt-image-1-mini`, `gpt-image-1.5`, `o3`, `o3-pro`, `canopylabs/orpheus-3b-0.1-ft` on Together, `grok-build-0.1`. If you still use one and it follows the catalog, enter a price for it, or its requests have no cost.
  - It has format 2, so audio, image and video tokens have prices of their own, also without the daily refresh. OpenAI's `gpt-realtime-*` models are priced now.
- **Janus refuses to start with settings that cannot work**, and names the setting and its value. Until now it accepted them without a message. Check:
  - `JANUS_USAGE_RETENTION_DAYS` and `JANUS_AUDIT_RETENTION_DAYS` must be at least 1. A zero or negative value deleted the whole log at the next daily cleanup. To keep records longer, set a larger number.
  - `JANUS_OFFLINE`, `JANUS_STIG_PROFILE`, `JANUS_TLS_REQUIRE`, `JANUS_TLS_SELF_SIGNED`, `JANUS_TRUST_DOD_ROOTS`, `JANUS_COOKIE_SECURE`, `JANUS_UPDATE_CHECK`, `JANUS_PRICE_CATALOG_REQUIRE_SIGNATURE`, `JANUS_DEV_AUTH` and `JANUS_DEV_AUTH_ALLOW_UNSAFE` must be true or false (1, yes, on, 0, no and off also work). A misspelled value left the protection off.
  - `JANUS_PURGE_JOB_TIME_UTC` must be a time of day such as `02:00`, `JANUS_SMTP_PORT` a number from 1 to 65535, and `JANUS_MAX_RESPONSE_BYTES` at least 1.
- **List every proxy in `JANUS_TRUSTED_PROXIES`.** Janus now reads `X-Forwarded-For` from the right and takes the first address that is not a trusted proxy as the caller. If more than one proxy is in front of Janus (a CDN and an ingress controller, for example) and only one is listed, everyone appears as the other proxy and shares its sign-in limit.
- **The voice button can appear in Chat right after the upgrade.** That happens for people who already have a voice model (`gpt-realtime-*`, `gpt-live-*`, `grok-voice-*`) that is enabled, priced and granted. To wait, turn off Voice calls under Administration → Chat → General. Voice calls open only from the address in `JANUS_PUBLIC_URL`, over https, and a proxy in front of Janus must pass WebSockets and the `Origin` header.
- **Children have no web search in Chat unless Janus's own search is set up** (Administration → Chat → Tools), or their age range lets the model's provider search. Until now a model chosen directly searched at its provider, where Janus cannot check what it finds.
- **Policies that are combined can block less or more than before.** When a mandatory organization policy and a team, model or token policy both apply, each keeps its own mode for what it looks for. See Security, and look at Administration → Safety & Security → Security → Bindings → Explain effective policy, which now has a row for each policy.
- **A bare provider number (NPI) is no longer reported.** A ten-digit number counts as a US provider number only near a word such as NPI or provider, or under such a key or column heading.
- **Directory sync (SCIM) leaves break-glass administrators alone.** These are the accounts whose address is on `JANUS_BOOTSTRAP_ADMIN_EMAILS`, and the administrator made by first-run setup. If you use directory sync, keep the variable set, take people off the list when they leave, and switch them off by hand. An account that a sync switched off before the upgrade stays off; the documentation says how to recover it (Bootstrapping the first administrator → Guard rail).
- **First administrators need an address the sign-in provider vouches for.** An address the provider marks as not verified no longer makes anyone an administrator. When the provider says nothing about it, only the main provider (`JANUS_OIDC_PROVIDER_URL`) is trusted. If your first administrator signs in through an added provider that sends no `email_verified`, give them the role under People. Roles already given stay.
- **Find service tokens that lost their expiry date.** Until now, changing the name or description of a service token removed its expiry date without a word, so it never expired. Open Administration → Service tokens and set a new date where one is missing. To see what was lost, filter the audit log by the action `service_token_updated` and look for entries with an `expires_at` before and an empty one after.
- **Image and video safety findings are now deleted after 90 days, or beyond 100,000**, like other findings. The first cleanup runs within an hour of the upgrade. Export older ones first if you need them.
- **Upgrading from 2026.12.3 runs migrations 0109 to 0120, 0130 and 0131.** They add tables, columns and indexes, and take past classifier runs out of the hourly request counts.
  - On PostgreSQL the replicas that still serve are not held up, and the large indexes are built in the background after the start. On SQLite everything happens before Janus answers.
  - With a request log of many millions of rows this takes minutes. The Helm chart's startup probe allows 30 minutes. If you use `helm upgrade --wait`, also give it a longer `--timeout` than its default of 5 minutes.
  - On a Linux server set up with `install.py`, `janus-ctl upgrade` of 2026.12.3 and earlier reports an error after one minute, while Janus goes on with the upgrade. Follow it with `journalctl -u janus -f`, or run `sudo python3 install.py upgrade` with the `install.py` of this release, which waits up to 30 minutes.
- **Allow 3 more seconds for a stop.** Set `terminationGracePeriodSeconds` above `JANUS_SHUTDOWN_DELAY` + `JANUS_SHUTDOWN_GRACE` + 8 seconds (was 5). The chart's default of 45 already fits the default grace of 30.
- **No environment variable was renamed or removed.** `JANUS_STOP_GRACE_PERIOD` is new and is read by Docker Compose, not by Janus.
- **Scripts and integrations** may notice these changes:
  - Deleting a grant, quota, alert, blocking rule or administrator group that does not exist answers 404. It answered success.
  - Someone who signs in with a temporary or expired password can only change it or sign out; everything else answers 403 `password_change_required`. A two-factor code works once.
  - A failed alert webhook is tried twice more, so a receiver can get the same alert more than once.
  - Giving a sign-in provider another issuer while accounts belong to it answers 409 with param `confirm_same_directory`, until the request is sent again with `confirm_same_directory: true`.
  - Each access log line now has the user ID of the signed-in person.
  - Janus starts while the identity provider is down. An alert that relied on a failed start should watch for the log line `identity provider not reachable at startup`.

### Security

- **Callers can no longer invent their address.** `X-Forwarded-For` is read from the right, past the proxies in `JANUS_TRUSTED_PROXIES`. Addresses with a port (Azure Application Gateway, some AWS load balancers) and IPv6 addresses in brackets are understood.
- **Sign-in protection is stricter.** Wrong passwords sent at the same moment all count, password checks inside a session count too, a two-factor code works once, and a temporary or expired password must really be replaced before anything else. First-run setup cannot create more than one administrator.
- **Administrator access cannot come from an address nobody checked.** See First administrators under Before you upgrade. An account that came from a sign-in provider is promoted only when the person signs in through that provider, not with a password or a smart card for the same account.
- **Accounts stay with their person.**
  - For directory sync, choose which provider synced people sign in with (Administration → Settings → Sign-in & provisioning → Synced people sign in with). Their `externalId` is then matched with that provider (with LDAP, the entry's permanent ID or DN), nobody can claim a synced account through another one, and it cannot be deleted until another one is chosen. Without a choice everything works as before.
  - The slug of a provider cannot be changed once somebody has signed in with it. Janus asks before it accepts another issuer for a slug that accounts belong to, also when a deleted provider is added again. It does not ask when `JANUS_OIDC_PROVIDER_URL` is pointed at another server.
  - An LDAP or Active Directory person who is renamed or moved to another unit keeps their account. Janus goes by the directory's permanent ID. Existing accounts switch over at their next sign-in.
- **A team, model or token policy can only add to a mandatory organization policy.** A more specific policy of the same kind could replace what the mandatory check looked for.
  - Each class, term list, rule, category and direction now keeps the mode of the policy that brought it. Where two policies look for the same thing, the stricter mode applies.
  - A team policy that checks content with the other method (categories or Llama Guard) is asked beside the mandatory policy's check. It was ignored.
- **Checks read what they used to skip.** Chat messages in an unusual form, a tool's own data under any name, text files that are not UTF-8, file names, transcripts, batch output files, and refusals and spoken answers in streamed replies are now read. Requests that slipped through can now be blocked or redacted.
  - Text sent as token numbers cannot be read. It is refused with 400 under a check that blocks or redacts, and for people under Child Safety. LangChain users of `OpenAIEmbeddings` must then set `check_embedding_ctx_length=False`.
  - A request that has the same key twice in one message is refused under a check that blocks or redacts.
- **Codex WebSockets are refused where a check applies.** Codex signed in with ChatGPT opens a WebSocket that Janus cannot check. When a Security Gateway check covers the person, the inspecting proxy refuses it and Codex goes on over HTTPS, where every request is checked. Without such a check it is relayed and listed under Activity as "WebSocket, not inspected".
- **A revoked key stops working through the inspecting proxy at once**, also on connections that are already open. A compressed request that unpacks past 32 MB counts as too large to check, not as checked.
- **Stored responses and files of other people stay out of reach** also with escaped IDs and request bodies over 32 MB. Cookies of providers no longer reach callers.
- **Secrets stay out of logs.** What people search for no longer reaches the log when the search service does not answer, and webhook addresses, which can contain a secret, are shortened to the host. Troubleshooting captures mask every sign-in token header that the request log masks; captures made before the upgrade keep the old values until they expire or are deleted.

### Added

- **Voice calls in Janus Chat.** The button left of Send starts a call. A voice model does the talking, and the chat model you picked gives the answers, with the tools you have switched on. That is the same for every voice.
  - Interrupt at any time. What is said becomes normal, encrypted messages of the chat, so you can read it, search it and go on by typing. Sound is never stored.
  - Choose the voice under Tools & models and press play to hear it first. A sample is billed like a very short call.
  - A chat has one call at a time. What is typed in the same chat elsewhere during a call stays in the thread, and the chat model knows it. After a lost connection, Try again works within a few seconds and ends the call that was cut off, with its transcript and cost kept.
  - Calls are billed to the team or person under Working under. The last message of a call shows its length and cost.
  - What a person says counts as activity for the idle sign-out, as typing does. Silence and the voice's own speech do not.
  - Administrators choose which voice models people may talk to, and the default voice, under Administration → Chat → Voice calls. Turning voice off ends running calls within seconds.
- **Voices from your own speech models.** Put a voice together from a speech-to-text and a text-to-speech model, on your own servers or at a provider, under Administration → Chat → Voice calls → Add a voice. It works with every chat model and needs no live voice model.
  - Every question and every sentence is checked before it is spoken, so these voices also work where a security policy refuses live voice. A blocked sentence does not end the call.
  - Models that write while you speak are used live (Voxtral Realtime on vLLM, OpenAI's live transcription models); others get a recording after each pause. Answer me after, under Tools & models, sets how long the voice waits for you: a short, normal or long pause.
  - When nothing of the answer is ready after 1.5 seconds, the voice says "Let me think about that." or "I'll look that up.", and after 15 seconds once "Still working on it." These lines are in English only. A paid speech model bills them about once a day for each voice and replica.
  - The documentation has a guide for running speech engines yourself (Self-hosted engines → Speech engines for voice calls).
- **Live voice calls for programs.** With a Janus token and an OpenAI client, a program can hold spoken conversations over a WebSocket: OpenAI's Realtime models and xAI's Grok Voice at `/v1/realtime`, and OpenAI's GPT-Live models at `/v1/live/sessions`. Only the base URL and the key change.
  - All audio passes through Janus and is never stored. The provider's key never reaches the caller. WebRTC and SIP calls and client secrets are refused, because they go past Janus.
  - Voice is off until an administrator enables, prices and grants a voice model. The price catalog has no prices for GPT-Live and Grok Voice yet, so enter them yourself.
  - Each call is one row in the request log with its length, usage, cost and why it ended. GPT-Live and Grok Voice are billed by the length of the call, Realtime models by the tokens each answer reports. Usage that was never reported is shown as missing, not guessed.
  - Used-up quotas, revoked tokens, disabled people, removed access and models turned off end a call within seconds, on every replica.
  - Administration → Settings → General → Voice calls sets the longest call (60 minutes), the silence that ends a call (5 minutes), calls at once per person (2) and per replica (50), and whether the provider may search the web or call MCP servers (no).
  - New error codes `policy.voice_limit` and `policy.voice_event_refused`, and metrics `janus_voice_calls_active`, `janus_voice_calls_started_total` and `janus_voice_calls_ended_total`.
- **Security checks for live voice.** The Security Gateway reads both sides of a call as text while it is spoken, and a match in block mode ends the call. Part of a sentence can be heard before that. A policy can refuse live voice altogether (Refuse live voice calls), and a check in redact mode always does. Child Safety allows voice calls only where the age range has Talk in live voice calls on.
- **Voice on your own SuperGrok or X Premium+ plan.** Select `grok-voice-latest` on the Subscriptions page. Chat then offers it as "(your plan)", and programs call `my/xai/grok-voice-latest`. The plan pays. If it cannot take a call, Janus says so and never uses the organization's key instead.
- **Experimental: voice on your own ChatGPT plan.** Off by default (Administration → Settings → General → Voice calls → Let people talk on their own ChatGPT plan).
  - **OpenAI does not document this connection for other programs, and its terms do not cover it.** It can stop working at any time, and OpenAI could limit an account that is used this way. Ask OpenAI before you offer it to other people.
  - Janus needs outgoing connections on TCP 443 to any internet address for it, because the media servers are plain IP addresses that change.
  - It is not available to people under Child Safety, in offline mode or in the FIPS edition.
- **Read aloud in Chat.** A speaker button under a finished reply reads it aloud. Code, tables, formulas and web addresses are left out.
  - It is there when Voice calls is on, a text-to-speech model responds that the person may use, and for children the age range allows live voice calls. Tools & models says which voice reads.
  - The first sentence plays while the rest is made, and nothing more is made after a stop. Each part is a request to the speech model with its price, quotas and checks, listed as `janus-chat-read-aloud`. It counts toward a quota on Sound minutes, not on Sound clips made. The sound is not stored.
  - API: `POST /api/v1/chat/conversations/{id}/messages/{message}/speech`.
- **Chat models use their provider's own web search.** Grok, OpenAI, Claude and Gemini models search at their provider, also behind routers, pools and managed models. A request never gets both that search and Janus's.
  - **Janus cannot check what a provider's search finds.** If you rely on a security policy to check what models read, turn off Let a model's provider search the web and X, and open pages (Administration → Chat → Tools). Janus then searches and opens pages itself, and there is no X search. The switch is on by default. Each person can also turn the provider's search off for their own chats.
  - When a provider refuses to search for a model, Janus searches in the same reply, if its own search is set up and allowed, and the reply says so.
  - A reply says who searched, for example "Searched the web with Grok". Sources are numbered links in the answer for every provider, and they stay in shared chats and exports. Google's search suggestions are shown under its answers.
- **Web search for children is a choice for each age range.** By default Janus searches and opens the pages itself and checks both before the model reads them, and there is no X search. An administrator can let the model's provider do all three for an age range (Administration → Safety & Security → Child Safety → Age ranges → Web search in Chat).
- **Chat shows only what works.** Making and editing pictures, videos, music, attached sound, voice calls, web search through your search service, deep research and Compare disappear while nothing can serve them for that person, and come back by themselves.
  - Something is not responding after three failed checks in a row, the point where administrators are alerted. All replicas share the count.
  - Chat models that do not respond stay in the picker, marked, and cannot be picked. Nothing typed is lost.
  - Administration → Chat → General lists what is missing, why, and where to put it right. API: `GET /api/v1/admin/chat/features`.
- **Chat models know today's date**, in the person's own time zone, typed and in voice calls.
- **Choose who pays for classifier runs**, the calls Janus makes for security checks, Auto-routing and Usage insights (Administration → Settings → General → Cost of classifier runs). Separate pool, the default, is how it was. Add to the request puts the cost on the person, team, token and model of the request and counts it toward their budgets. People then see it in Requests, its CSV and the dashboards. A change applies to new requests only.
- **People see a notice while prompts are recorded.** While an administrator records prompts or answers for troubleshooting, everybody whose requests can be among them sees it on every page, with the end time. People who only use an API token do not see it, so tell them yourself.

### Changed

- **Classifier runs are no longer counted as requests** in reports and on dashboards. They raised the number of requests and hid failures. Reports over past periods now show fewer requests, and the real success rate and speed. The runs have a line of their own with their count and cost.
- **Request quotas no longer count what Janus refused**, so a client that keeps trying is let back in when the window allows. That includes questions a policy or Child Safety answered itself. Requests the provider failed still count.
- **Team quotas and rolling quotas no longer slow down every request.** Each replica keeps the total for up to 5 seconds, as it did for personal quotas, so a team can go over its limit by up to 5 seconds of traffic.
- **"Per 1,000 pages" is no longer offered when you add a price.** Janus has no endpoint for text recognition, so nothing was ever billed by the page. Prices already there stay.
- **A reply in Chat stays on one route.** With Auto-routing, the tool steps of a reply go where its question went, with the same thinking level. Before, search results could move the reply to a bigger, slower model. The request log shows "Same reply".
- **Voice models have the type Live voice** (`gpt-live-*`, `gpt-realtime-*`, `grok-voice-*` and Gemini Live), so no chat picker offers them. A type an administrator set is kept. xAI does not list its voice models, so Janus adds `grok-voice-latest` and `grok-voice-3.0` to xAI upstreams, turned off.
- **Streamed Claude answers without an output cap can use the model's whole output limit** (128,000 tokens from Claude 4.6 on). They stopped at 64,000.
- **Chat on AWS Bedrock refuses what it cannot pass on.** Tools, pictures and other files, `response_format` and `n` above 1 get a 400 that names the field. They were dropped without a word or sent as text. `top_p`, `stop`, `max_completion_tokens` and developer messages now reach the model. In a pool, such a request goes to a member that can take it.
- **Child Safety: no picture from a streamed reply**, because the image check reads whole replies only. An image request with streaming on is refused, and a streamed chat reply stops before the picture. Pictures without streaming work as before.
- **Deleting an age range asks where its children go.** Child Safety names them, and the strictest built-in range is preselected. A change through the API that leaves out a range moves its children to the strictest built-in range.
- **Chat replies finish while Janus is updated or restarted**, within the shutdown time you set (`JANUS_SHUTDOWN_GRACE`, 30 seconds by default). The Docker Compose file gives Janus 45 seconds to stop. Docker stops a plain container after 10, so use `docker run --stop-timeout 45`.
- **A video made in Chat is kept once**, with its chat. The second copy under Settings → Files goes as soon as the chat has its own. Copies made before the upgrade stay until they expire or are deleted.
- **A temporary chat you delete is removed for good right away**, instead of 30 days later.
- **After a Business key has lapsed**, existing security policies, managed models with a fallback, email alerts, identity providers and the directory can be edited or turned off. Turning one of them on again still needs a key.
- **Administration → Requests shows "10,000+"** when more requests match, so the page no longer waits for all of them to be counted. Paging goes on past that; the CSV export and the API still count exactly.
- **Two administrators no longer undo each other under Administration → Chat.** A save sends only what was changed. When somebody else changed the same setting meanwhile, nothing is saved and the page says so. `PUT /api/v1/admin/chat` takes an optional `base` for this and answers 409.
- **Alerts:** each person gets an email of their own, so one address that no longer works does not stop it for everyone. Quota alerts state dollars and minutes. An upstream that stays down is announced again after 24 hours, and when only one replica cannot reach it, the alert names that replica. A license that renews by itself raises no expiry alert while its last sync is healthy.
- **Audit log:** changes to the directory and to identity providers show every setting before and after, and whether a secret changed. Deleting a grant, quota or alert rule records what was removed. A change is recorded even when the browser disconnects while it is being saved.
- **Errors:** report, team and sign-in errors have every documented field (`type`, `request_id`, `docs_url`), and the error catalog explains each code. Admin calls for something that does not exist answer 404 instead of 500.
- **`openapi.json` is valid and complete again**: what to send for 76 more calls, which calls accept a personal API token, missing query parameters and correct success codes.
- **API updates keep what you leave out.** Updating a service token, identity provider, the directory or display preferences no longer resets fields that are not sent. Removing a service token's expiry takes an explicit empty `expires_at`.
- **Faster pages.** Chat, the model list, Models, Service tokens, People, Teams, Upstreams, Requests and the dashboards need far fewer database reads. Jobs per day and typical speed on the Models page are refreshed every 10 minutes. `GET /api/v1/models` takes `activity=false` to leave them out.

### Fixed

- **SQLite: a person leaving a page before it had loaded could leave the gateway answering errors until a restart.** A newer SQLite driver (SQLite 3.53.4) fixes it. PostgreSQL was not affected.
- **Stopping Janus could lose usage records.** A panic at the very end of a stop could drop usage that was not written yet.
- **Load-balanced pools:**
  - A server that recovered from an outage gets traffic again. It could stay out of rotation until the replica restarted.
  - One short outage takes a busy member out for 5 seconds, as documented, not for up to 2 minutes.
  - When Google's sign-in fails for a Vertex member, the next member answers.
  - After a failover the next model gets the settings the caller sent, not the ones fitted to the model that failed.
- **AWS Bedrock and Google Vertex AI:** Bedrock models whose ID contains a colon, such as Claude, are no longer refused for a wrong signature. Vertex requests go to the address Google documents, and a replaced service account key is used from the next request on.
- **Claude:**
  - JSON schemas in `response_format` are enforced from Claude 4.5 on, where Claude supports the schema. A JSON answer that used web search is valid JSON.
  - `strict` on a function tool is passed on, and large numbers in earlier tool calls arrive unchanged.
  - A field Claude cannot serve, such as `n: 2`, gets a 400 that names it.
- **Gemini:** requests with sound, video or web search keep their web images, files, JSON schema, `tool_choice` and seed. The Gemini API accepts snake_case field names (`system_instruction`, `inline_data`, `mime_type`) for models of other providers too.
- **Answers that end early are reported as they ended.**
  - An answer that is not finished says `finish_reason: length`, also when it holds tool calls. An OpenAI refusal shows its text instead of an empty answer.
  - A stream that the provider breaks off is shown and logged as interrupted for Claude, Gemini and custom engines. A complete answer is no longer logged as interrupted when the provider closes the connection untidily after it.
  - When a connection drops in the middle of an event, the client gets a readable error. A reply that breaks off without streaming gets a 502 and is not billed.
- **Costs:**
  - Each result of a batch is priced on its own, so a long-prompt price applies only to long prompts.
  - Speech to text with a price for tokens and one per minute (`gpt-4o-transcribe`) is billed once: by the tokens the provider reports, else by the time of the audio. A price per second or per hour of audio now works too.
  - Speech from a model with only a price per minute, second or hour is billed by the length of the sound.
  - Web searches are billed when a reply is stopped or breaks off.
  - A stopped or cut-off Claude answer is billed for the text it delivered, marked as estimated. Stopping an answer about a picture or file no longer bills the file as text.
  - An xAI video is billed once, however often its result is fetched.
  - The video safety check records the cost its provider quotes.
  - A request without a price shows "No price" instead of $0.00 in a person's own list and dashboard.
- **Quotas:**
  - A request is no longer counted twice, or missed, when a counter is rebuilt while requests are running.
  - Monthly and weekly quotas of a person or service token are no longer reset by the nightly cleanup when usage is kept for a short time.
  - Hard-kill quotas stop Claude streams too. A request refused by one rate limit no longer uses up another.
- **Reports and dashboards:**
  - The provider reliability report leaves out requests Janus refused and requests the caller stopped.
  - Usage recorded before a model was renamed, or before its provider was removed, is back in the charts by model. The Team page shows every active member, not only 50. "Top teams" counts what each team used.
  - "30 d" and "90 d" figures cover exactly the days in the chart below them. Chat answers that used a tool show the speed of the answer itself.
  - Images, video, speech and music with a price per unit count as priced. The quotas report shows media limits in dollars, minutes or counts.
  - A security report that reaches back further than findings are kept says so.
  - A control character in a model name no longer breaks Excel downloads, and every file of one run states the same "Data through" time.
- **Security Gateway:**
  - A redaction changes only the text that matched; the rest of the request arrives byte for byte as it was sent. Redacting a number in tool-call arguments leaves valid JSON.
  - A card number is found beside its expiry date or a list number. Words, card numbers, Social Security numbers and secrets are found at the start of a line or after a tab in tool-call arguments.
  - A whole-word term ("berry") no longer stops or changes a streamed reply because of part of a longer word ("strawberry").
  - The request log says "Partly checked" when part of a reply, such as a picture or sound, could not be read, and "Redacted" for a streamed reply that was redacted.
  - Saving a policy that is switched off or bound to nothing no longer changes live traffic.
  - With a reply check or Child Safety on, the answer of a reasoning model is streamed as it is written. Checking a streamed reply takes about a quarter of the processor time it did.
  - Only chat completions get a synthetic refusal; every other endpoint answers 403.
- **Directory sync and sign-in:**
  - Removing one person from a group in Entra ID no longer empties the group, and disabling a person there disables them in Janus. Two changes sent at the same moment no longer undo each other.
  - Someone hired again after their data was deleted gets a new, empty account instead of an error.
  - Janus starts while the identity provider is down. API keys and password sign-in work, and SSO comes back by itself.
  - Signing in with a password or smart card no longer removes groups and the administrator role that come from your SSO provider. Email, name and groups that only UserInfo sends are read.
  - "This is the last active administrator" no longer blocks changes to other people. Administrators who have the role from a directory group get in-app alerts.
  - Sign-in during a database outage asks you to try again instead of saying the password is wrong.
  - `Authorization: bearer` in small letters is accepted.
- **Identity providers:** editing one opens with its saved values. The form was empty, and saving it reset fields and turned the provider on.
- **Service tokens:** the Edit form shows the expiry date and keeps it. A date now means the end of that day in your time zone.
- **Chat:**
  - A reply that reads several long pages or files no longer fails when they do not all fit the model. The longest are shortened, and the model is told so.
  - A message, a file or a draft can no longer land in the chat you just left. A rename or pin made while a message is being sent is kept, and so is the message.
  - Deleting a chat stops a reply still being written in it. The daily cleanup removes every chat and account whose 30 days are over, not only the first 200 of each, and files that storage could not delete are tried again.
  - When a provider refuses to answer, the reply says so. The model knows about a reply that an update cut short, so "Go on" works.
  - Deep research searches the web also when you turned web search off for your chats; it ran with nothing that could search. The administrator's switches and the rules for children still win. Later questions no longer pay for the report twice.
  - What a model says between tool steps is sent back to it once, not with every later step, which costs fewer input tokens. When a long chat is shortened, an answer is never sent without its question.
  - A reply that reads slow pages is no longer shown as interrupted while it is still working. One that could not be followed for over two minutes is read again when the connection is back.
  - "What did we talk about on Tuesday?" goes by your own time zone.
  - Length limits count characters, not bytes, so text in Cyrillic, Greek, Arabic or Chinese is no longer refused early, and searches in such scripts are not cut inside a letter.
  - One failed status check no longer loses a video that is still being made. Comparing models on a recording or video turns it into text once.
  - Exports and shared links include replies that are only a picture, a file or a question.
  - A new chat starts on your default model; only a model you pick yourself becomes the new default. Escape closes an open panel or menu without stopping the reply. Switching Memory no longer throws away instructions typed in the same panel. A chat whose first message was edited gets its automatic name.
  - GPT-6 Luna without a tool from its provider can use Janus's tools again.
- **Auto-routing:** an attached photo or PDF no longer makes a request look too large for the right route.
- **Personal plans:** stopping during a sign-in renewal, or two replicas renewing at once, no longer disconnects the plan.
- **Custom engines and video jobs:** a finished video that cannot be downloaded ends as failed with the reason, instead of staying in progress.
- **Alerts and audit forwarding:** Send test on an email alert rule really sends an email, to the administrator who pressed it. Alerts no longer hold up model discovery or usage recording. An outage that begins after a restart is announced, and with several replicas an outage is reported after three check intervals, as with one. Syslog forwarding no longer loses records when the server closes an idle connection or a replica stops.
- **Troubleshooting a crash:** a request that crashes inside Janus has a row in the request log, an access-log line and a stack in the log. Requests with invented HTTP methods can no longer grow memory and the metrics page.
- **Console:**
  - Grants, quotas and rate limits: search for and choose any person, not only the first 200.
  - Text typed for one managed model and canceled can no longer be saved onto another. Rate cards and upstreams open with the current values.
  - Unsaved changes stay when a page is refreshed in the background (Child Safety, and Administration → Chat, where leaving the page asks first). A default model that is off for now is shown as "(not available now)" and can be cleared.
  - "Copied" appears only when the text was copied, and copying works on gateways opened over plain http.
  - The license page no longer shows "none" as a message, and long price catalog addresses wrap on phones.
- **Installing:** the container health check works with `JANUS_TLS_SELF_SIGNED=yes` and `=on`, and `GOMEMLIMIT` in Docker Compose's `.env` takes effect.

## [2026.12.3] — 2026-12-29

### Security

- **High severity: a very large request to the password sign-in addresses could exhaust a gateway's memory.** These addresses answer before anyone has signed in, and Janus put no limit on how much they read. Someone without an account could make a gateway run out of memory and stop serving until it restarted. The problem gives nobody access and exposes no data. **All earlier versions are affected**, including gateways where everyone uses single sign-on. **Upgrade to 2026.12.3.** If you cannot upgrade right away, set a request size limit of 64 KB for addresses that start with `/auth/local/` in the proxy in front of Janus.
- **Every request that needs no sign-in now has a size limit.** Sign-in, first-run setup and documentation feedback requests larger than 64 KB are refused with 413. The forms for your own password and two-factor code, password accounts, identity providers and the directory have the same limit.
- **es-toolkit 1.54.0 and parse5 8.1.1** (GHSA-mc5p-3gj7-h877 and GHSA-wp8c-jm64-5g84), libraries the web console uses to show diagrams and formulas.

### Added

- **Text to speech on Google Gemini.** `/v1/audio/speech` now works with Gemini text-to-speech models on a Google Gemini upstream. OpenAI retires `tts-1`, `tts-1-hd` and `gpt-4o-mini-tts` on January 6, 2027. An OpenAI speech client can move to a Gemini 3.8 voice by changing only the model name, or without any change when it uses a managed model.
  - **Models:** `gemini-3.8-flash-tts`, `gemini-3.8-flash-lite-tts`, `gemini-3.1-flash-tts-preview`, `gemini-2.5-flash-preview-tts` and `gemini-2.5-pro-preview-tts`.
  - **Formats:** the 3.8 models return `mp3` (the default, as with OpenAI), `wav` and `pcm`. The 3.1 and 2.5 models return `wav` (the default) and `pcm`. A format the model cannot return, and a `speed` other than 1, get a 400 that says why.
  - **Voices:** each OpenAI voice name always gives the same Gemini voice, and Gemini's own voice names work too. The voices are not copies of OpenAI's, so listen before you switch. `instructions` sets the speaking style on the 3.8 models.
  - **Streaming:** `stream_format: sse` sends the audio as it is made, in every format the model returns. A stream that Google ends early is recorded as a failure (`upstream.stream_interrupted`) and the caller gets an error event.
  - **Billing and quotas:** requests are billed from the text and audio tokens Google reports, and sound-minute quotas count the real length of the speech. When Google refuses a text or returns no audio, the caller gets an error with Google's reason.
  - Documented under Pricing by modality → Voice.
- **More than one person can connect the same subscription account, if an administrator allows it.** This is off by default. Turn it on under Administration → Settings → General → Personal subscriptions → Let more than one person connect the same account.
  - Each person signs in to the provider themselves and has their own connection, model choices and history in Janus.
  - **People who share an account also share its limits, and the provider's terms may not allow sharing between people.** Check the terms before you turn this on.
  - The administrator's connection list marks these accounts as Shared account. The people using one are not told about each other.
  - Turning the switch off keeps existing connections and blocks new ones.

### Changed

- **Upgrading from 2026.12.2 runs no migrations.** No environment variables were added, renamed or removed.
- **Disconnecting a shared subscription account removes only that person's sign-in.** While someone else has the same account connected, disconnecting it or deleting a person removes the sign-in stored in Janus and does not cancel it at the provider. When the last person disconnects, Janus also cancels the sign-in at the provider, where the provider supports it (SuperGrok and X Premium+).

### Fixed

- **A refused SuperGrok sign-in could disconnect the person already using that account.** When someone tried to connect a SuperGrok or X Premium+ account that another Janus user had connected, Janus refused and also canceled the new sign-in at xAI. xAI does not say whether that ends the account's other sign-ins, so the first person's connection could stop working. Janus now only discards the refused sign-in.

## [2026.12.2] — 2026-12-19

### Added

- **Price catalog format 2.** Janus reads `https://janusedge.com/pricing/catalog-v2.json` first (and `catalog.json` only while format 2 is not published) and can price audio, image and video tokens at their own rates, service tiers and locations, music per song, per-second audio, searches, hours and percentage surcharges (for example Private Inference at ×1.4). The catalog is read forward-compatibly: prices this Janus cannot read are skipped and counted, never an error, and the Price catalog card says how many need a newer Janus. A model whose every price is unreadable stays unpriced rather than billed at $0. A format 2 file that fails its signature is an error, never a reason to fall back; a catalog URL you set is fetched exactly as given.
- **Audio, image and video tokens, service tiers and searches are measured.** Janus reads the per-modality token details providers report (OpenAI-shaped APIs including Responses, image and transcription usage; Gemini and Vertex native) and the service tier or location a response states (OpenAI `service_tier`, Anthropic service tier, fast mode and `inference_geo`, Bedrock `serviceTier`), and bills each part at its own rate, falling back to the plain rate when a model has none. Hosted web searches the response counts are billed at the model's `price_ksearch_nanousd` line, else the provider's built-in fee, else recorded as not priced. A request with no such parts or conditions bills exactly as before.
- **Billing conditions on upstreams and models.** Administration → Gateway → Upstreams → Edit and Models → Edit have a Billing conditions block (Service tier, Region) for an account billed differently that its responses cannot say (Spot, Private Inference, a US-only region). The model's setting wins over the upstream's, and what the response says wins over both. Invalid values are refused before anything is saved; changes are audited.
- **The request log shows what a request was billed as.** A request's details list each priced part with its tokens, rate and price line (Billed as), the billing conditions in force and where each came from, and searches with their cost.
- **Janus Chat settings are per person, and administrators can turn every one off.** The tool switches (Read web pages and every other tool) and the thinking level are now your own settings for all your chats, new and existing (temporary chats too), instead of one chat at a time. Administration → Chat → General → What people can use turns off, for everyone, attaching files, deep research, Compare, temporary chats, people's own instructions and the thinking choice, as well as any tool; Chat shows such a switch as "Turned off by your administrator" and Janus refuses it. A person's saved choice comes back when the administrator turns it on again.
- **Web page rules are edited in the console and apply live.** Administration → Chat → Web pages sets the rules for Chat's web page reader (private networks, allowed and blocked networks and sites, ports, HTTPS only, trusted certificates, proxy) without a restart; every replica applies a change within seconds. A `JANUS_WEB_*` variable set at startup still wins and shows its field locked. Loopback, link-local and cloud metadata addresses can never be opened, whatever is allowed. The proxy password is stored encrypted and never shown.

### Changed

- **A license key is now required.** With no key installed Janus is unlicensed: everything configured keeps running (proxying, sign-in, guardrails, quotas, reports), but creating new items (tokens, models, upstreams, quotas, rules, teams, schedules and the rest) answers 402 `license.required`, and every page shows a banner that cannot be dismissed until a key is installed. The Community key is free at https://janusedge.com/download#community-key. Installing a key and first-run setup are never blocked, and `/readyz` and `/healthz` are unaffected.
- **Administrators use license seats.** Members of an administrator group and administrator accounts created in advance need a free seat at their first sign-in (and when turned back on) like everyone else. Only the bootstrap administrator (`JANUS_BOOTSTRAP_ADMIN_EMAILS`, or the administrator created by first-run setup) can always sign in, so someone can always fix the license.
- **The node limit is enforced.** The earliest-started replicas, up to the key's node count (Community: one), are licensed. A replica outside that set keeps serving for 15 minutes, so rolling updates are unaffected, and then stops: `/readyz` answers 503 with `reason: license_node_limit`, the API and proxy answer 503 `license.node_limit`, and the log has one warning. `/healthz`, sign-in and the License & updates page keep answering on it. When a licensed replica stops, the next one takes its slot.
- **Helm chart: one replica by default, HA within the key's node count.** The chart keeps `replicaCount: 1`, what the Community key covers, with a PodDisruptionBudget of `maxUnavailable: 1` when it runs more than one replica. High availability (2 or more replicas) is an explicit setting for Business keys, within the key's node count. The chart README and values now say that a license key is required.
- **Music is metered per song.** Each Google Lyria track is one item of kind song with its real length, billed by the model's `price_item_nanousd@kind=song` line or, without one, recorded as measured with no price set (listed on the System page). A prompt the provider refused counts no track and is not billable. Previously each track was recorded at $0 and a refused prompt counted as a 30-second track.
- **Upgrading from 2026.12.1 runs migrations 0107 and 0108** (`0107_billing_conditions`: a `billing_conditions` column on upstreams and `billing_detail` on usage events; `0108_chat_user_prefs`: tool switches and thinking level on each person's chat settings). No environment variables were added, renamed or removed. **Read before upgrading:**
  - **An install without a license key becomes locked for new items** until a key is installed (the Community key is free at https://janusedge.com/download#community-key). Nothing configured stops working.
  - **Administrators now use seats.** If administrators were what kept you under the seat count, a new administrator's first sign-in can now be refused; only the bootstrap administrator is exempt.
  - **The node limit is enforced.** A Community or keyless install running 2 or more replicas keeps one replica serving after 15 minutes: scale to one, or install a key with more nodes.
  - **Helm: the chart default is one replica.** Business HA installs set `replicaCount: 2` or more explicitly, within the key's node count; a Community install keeps `replicaCount: 1`.
  - Chat: each person's tool switches and thinking level start from the defaults (everything on); switches, thinking levels and image-model choices made on single chats before the upgrade are not carried over (the old values stay in the database, unread).

### Fixed

- Janus Chat said "the music model sent no track" when Google's content filter refused a music prompt (usually one that names a real artist or song). The Create music step now says the filter blocked it and how to reword it, and the model is told the same so it can retry. A Gemini reply the filter blocked ends with `finish_reason: content_filter` and Google's reason in `message.refusal`, buffered and streamed. Provider errors in Chat's activity are shown in words instead of raw JSON (`{`).
- Janus Chat music on Lyria failed with 503 `upstream.unavailable` after 30 seconds: Lyria sends nothing until the whole track is made, and the call had the text first-byte limit. Music model calls now wait like other media, still bounded by the total upstream timeout.
- The request log said "1 tokens" for a one-token part under Billed as; it now says "1 token".
- With no license key installed, the License card's over-the-limit warnings said "this key covers 1"; they now name the Community limits ("Community allows 1 node", "Community allows 25 seats").

### Security

- **Vite 6.4.6** (GHSA-p4f5-76q4-ffq7, critical, in the Vite development server). Build tool only: the gateway image never runs it.

## [2026.12.1] — 2026-12-15

### Added

- **Custom engines: connect any HTTP inference server.** The new Custom engine upstream type serves models from an inference server that does not speak the OpenAI API. Each model is a JSON template that says how to call the engine and where the result is in its answer. Janus translates standard requests at the upstream, so callers, apps and Janus Chat use the normal API, and grants, prices, quotas, routing, rules, the Security Gateway and Child Safety apply as to any other model.
  - **Every kind of work:** chat (`/v1/chat/completions`, answered whole or streamed, from engines that send server-sent events or one JSON object per line), images and image edits, video (engines that answer at once, or that start a job and finish later, which becomes a Janus video job), speech, transcription, embeddings and reranking. When the template points at the usage the engine reports, Janus uses it; otherwise Janus estimates it and marks the record as estimated.
  - **Builder:** Administration → Gateway → Upstreams → a Custom engine upstream → Models. Tick what the model takes and makes, drag or tap parameters into the request body, fill a section from a curl command, and pick the result, job id and job state by tapping them in an example answer. Presets cover OpenAI-compatible APIs, Diffusers, Hugging Face Inference Endpoints, TGI and TEI, Ollama, KoboldCpp, Whisper ASR webservice, and Replicate- and fal-style queues. Run test sends one request and is never billed. Insert as → Always a list (`{{input|list}}`) sends a list to engines that take only lists, even when the caller sends one string. A saved model waits for approval under Models.
  - **Limits:** chat models on a custom engine cannot call tools (Janus Chat offers them none, and a request with tools gets 400 `tools_unsupported`) and take images only when the template says so. Templates run no code and hold no secrets; Janus sends requests only to the upstream's host and fetches result links from another host only when the template lists it.
  - Documented under Self-hosted engines → Custom engines, with an example for each kind of work.

### Changed

- **Switched-off Security Gateway policy sections no longer apply.** When several bound policies match a request, they now combine check by check: only the checks a policy has switched on take part. A policy with a section off no longer hides another policy's check of that kind (for example, an upstream policy with secrets off no longer stops the organization's secrets redaction), a switched-off check never runs, not even in observe, and it never relaxes a mandatory floor. When two policies both switch on the same check, the most specific still wins and a mandatory floor can only be tightened. Explain effective policy lists only switched-on checks and shows, for each policy, which checks it adds.
- **An identity-provider outage no longer makes a replica unready.** `/readyz` stays 200 with `"degraded": true` and the identity provider marked unreachable, so API tokens and existing sessions keep working; it answers 503 only when the database cannot be reached or the replica is shutting down. `/auth/health` and the sign-in page still report sign-in as unavailable. Each replica logs one warning when the outage is confirmed and one line when the provider is back, never on every probe.
- **Totals show amounts under a cent as <$0.01.** Dashboards, spend cards, Org pulse, quota bars and limits, report tables, charts and summaries, PDFs and scheduled delivery summaries show "<$0.01" for a non-zero amount under one cent (instead of $0.00, $0.000004 or $0.0042), with the exact amount on hover; a credit under one cent reads "-<$0.01". Per-request figures keep the exact amount: the request log and its details, routing evaluation rows, and per-request columns in reports such as cost per request. The request-log CSV export now writes the exact amount; it used to round costs under a millionth of a dollar.
- **Run again on a report** re-runs a saved report with its current settings. A one-off run keeps its own settings (same period, filters, grouping and parameters), and a drill-down level keeps its breadcrumbs, so you can still go back up. New API: `POST /api/v1/reports/runs/{id}/rerun` (409 `run_active` while the run is queued or running; 403 `rerun_not_available` on someone else's personal report).
- **Percentages near 100% keep two decimals.** 99.95% availability no longer reads as 100%: values within a point of 100 show two decimals, and only exactly 100 reads as 100%, on screen, in PDFs, Excel downloads and delivery summaries.
- **Janus Chat videos:** the length asked for (1 to 20 seconds) now reaches self-hosted video engines, the reply states the clip's real length, and Chat waits up to 30 minutes for a video instead of 10.
- **Self-hosted video jobs are billed for the length the engine made.** For vLLM-Omni, Janus reads `duration_s`, else frames ÷ fps, before the `seconds` value, which vLLM-Omni leaves at the length asked for; a 17-frame, 16 fps clip is billed as about 1.06 seconds, not 4.
- **Upgrading from 2026.11.4 runs migration 0106** (`custom_engine_model`, a new table for custom engine templates); no existing table changes. No environment variables were added, renamed or removed. Readiness probes: keep the Helm chart's settings (`/readyz` every 10 seconds, 5-second timeout, unready after 3 failures) or use the same elsewhere; they now fail only on database loss or shutdown. Email: `JANUS_SMTP_FROM` may now carry a display name (`Janus <janus@example.com>`); see Fixed.

### Fixed

- Email from Janus failed on real mail servers whenever `JANUS_SMTP_FROM` had a display name (`Name <address>`): report emails, test emails and alert emails were all refused (Amazon SES answers 553). The mail envelope now uses the bare address and the From header keeps the name; a `JANUS_SMTP_FROM` that is not an address fails with a message naming the setting. Alert emails now carry the Date, Message-ID and MIME headers receiving servers expect, so they are less likely to be marked as spam, and an alert title cannot add headers.
- A Janus Chat video on a self-hosted vLLM-Omni engine (Wan 2.2) failed with "prompt Field required": the engine reads only form fields. JSON video requests to self-hosted OpenAI-compatible engines are now sent as a form with the same fields; cloud providers and form requests are unchanged.
- On PostgreSQL, a Janus Chat reply that was making a video was marked interrupted after 30 to 60 seconds, because the reply's keep-alive write failed.
- A Stop, or a reply's final state, could be lost when the database was slow: the reply never showed Stopped and was later marked interrupted. These writes are now retried for up to 30 seconds instead of dropped.
- The composer's tools count listed tools (web search, create images, files, memory) for models that cannot call tools; it now shows only what the model can use.
- The provider reliability PDF left every cell of its Share column blank. A ranking by a rate such as availability now shows each group's share of the requests, and the column is left out when there is nothing to share.
- The custom engine model list was unreadable on a phone (one letter per line); it now shows one card per model.

- The provider reliability report listed the providers furthest from target by internal id instead of by name, on screen and in the PDF; it now shows their names. The Day column of the by-day table beside the chart is no longer cut off.

### Security

- **Built with Go 1.26.12** (GO-2026-7037, GO-2026-7039, GO-2026-7049, GO-2026-7051, GO-2026-7052 in `net/http` and `mime/multipart`).
- **react-router 7.18.7** (open redirect, cross-site scripting in meta refresh, ReDoS in matchPath, prototype pollution, CSRF origin bypass) and **DOMPurify 3.5.1** (SAFE_FOR_TEMPLATES bypass, reached through Mermaid diagrams in Chat replies).

## [2026.11.4] — 2026-11-30

### Added

- **Several gateway replicas ride out restarts and database failovers.** Janus is built to run as several replicas behind a load balancer on a highly available PostgreSQL (for example a CloudNativePG cluster), and now keeps serving while pods restart and while the database primary moves:
  - **Readiness drain on shutdown (`JANUS_SHUTDOWN_DELAY`).** On SIGTERM, `/readyz` answers 503 with `"draining": true` at once (liveness `/healthz` stays 200) and every response carries `Connection: close`, while the gateway keeps serving for the delay so the Service and the ingress stop sending it requests first. Default 0 (no delay); about 10s is recommended on Kubernetes. A second signal ends the delay early.
  - **Configurable shutdown grace (`JANUS_SHUTDOWN_GRACE`, default 30s).** In-flight requests and streams get this long to finish after the listener closes. Keep the pod's `terminationGracePeriodSeconds` above delay + grace + 5 seconds. A stream cut off at shutdown still gets a usage record.
  - **Database connect timeout (`JANUS_DB_CONNECT_TIMEOUT`, default 5s, 1s–2m).** A new PostgreSQL connection gives up after this long instead of waiting about two minutes for TCP when a primary has just crashed, so replicas reach the new primary quickly. A `connect_timeout` in `JANUS_DATABASE_URL` or `PGCONNECT_TIMEOUT` takes precedence. Connections also use TCP keepalive and a TCP user timeout.
- **Helm chart: high-availability settings.** `podDisruptionBudget`, `topologySpread`, `shutdown.delaySeconds` / `shutdown.graceSeconds`, `terminationGracePeriodSeconds`, `database.connectTimeoutSeconds` and `trustedProxies`, plus an example values file for three replicas on a CloudNativePG cluster (`examples/values-ha-cloudnativepg.yaml`). The chart refuses a pod grace period too short for the shutdown settings.
- **Offline installs.** `install.py install --offline` and `upgrade --offline` install from a downloaded release (`--archive` and `--checksums` are required) and write `JANUS_OFFLINE=true`, so the gateway makes no update or price-catalog checks on its own. An existing value is kept on upgrade.

### Changed

- **A database outage is a retryable 503, never a sign-out.** While the database cannot be reached, API tokens, service tokens and browser sessions that cannot be checked get 503 with `Retry-After: 2`, never 401 or a sign-in prompt; only a token that is unknown, revoked or expired is refused. A token the replica verified in the last 30 seconds keeps working during the outage, and recently resolved model names keep resolving. The same applies to the inspecting proxy, the native Gemini API, video job lookups and media quota checks.
- **Usage records survive a database restart or primary switchover.** A usage write that fails because the connection was lost, refused, timed out or the server was shutting down is retried for up to 45 seconds, and never written twice.
- **Scheduled report delivery waits out a database outage.** It retries instead of telling a recipient they no longer have access or failing a webhook for good.
- **Upgrading from 2026.11.3** adds no database migrations. Behavior off Kubernetes is unchanged apart from the 5-second database connect timeout and `/readyz` reporting `draining` during shutdown. On Kubernetes, set `JANUS_SHUTDOWN_DELAY` (or the chart's `shutdown.delaySeconds`) to about 10s to get the drain. Tested on a development cluster: a rolling restart under load (about 1,400 requests) failed none; while the only database instance was shut down and restarted (about 3 minutes), all 283 chat calls succeeded, model listings that could not be checked got 503 with Retry-After (never 401), and every completed call has exactly one usage record.

### Fixed

- Every rolling restart of a gateway pod could fail a few requests (502 or a reset connection) while the load balancer still sent it traffic.
- During a database outage, discovery could spin in a tight loop and write hundreds of thousands of log lines a second.

## [2026.11.3] — 2026-11-29

### Added

- **AI subscription tools go through Janus (inspecting proxy).** Coding tools signed in with a vendor plan (Claude Code, Codex, Gemini CLI, GitHub Copilot CLI, Cursor CLI) talk to the vendor directly and used to bypass Janus. Janus can now be the HTTPS proxy those tools use (`HTTPS_PROXY`, with the person's Janus API key as the proxy password). It is off by default: set `JANUS_INSPECT_PROXY_ADDR` (for example `:3128`) and an intermediate CA in `JANUS_INSPECT_PROXY_CA_CERT` and `JANUS_INSPECT_PROXY_CA_KEY`. On the checked sites (`JANUS_INSPECT_PROXY_HOSTS`; by default the Anthropic, OpenAI, ChatGPT, Gemini, Code Assist, xAI and Mistral APIs) requests are relayed unchanged and each model call is recorded: person, tool, provider, model, tokens and the vendor account used, never the vendor credential (only a short fingerprint). Every other site is passed through unread, or refused with `JANUS_INSPECT_PROXY_UNKNOWN_HOSTS=deny`; the proxy only reaches port 443 on public addresses. These calls are paid by the vendor plan, so they are kept out of the request log, quotas, budgets and spend.
  - **Security Gateway policies apply** to each model call before it is sent, the same policies as the person's API traffic. The proxy never changes a request, so a redact rule blocks. A blocked call gets an error in the tool's own format ("Blocked by Janus: …"), never reaches the vendor, and is listed under Security → Violations as found through the inspecting proxy. `JANUS_INSPECT_PROXY_FAIL_MODE` (`closed`, the default, or `open`) decides a call whose check fails or times out.
  - **A switch per group:** Administration → People → Groups → Subscription AI tools (Allow, the default, or Block), also on identity-provider groups. A person in any blocked group, and every child Child Safety covers, has every call on the checked sites refused with a message pointing to Janus Chat and to using a Janus API key. Service tokens are not affected. Changes are audited.
  - **Administration → Safety & Security → AI subscription tools** shows the proxy settings, the certificate people install (subject, expiry, fingerprint), 30 days of activity by person, tool and provider, every call with filters, and Device setup: certificate install scripts per operating system and a Claude Code managed settings generator. The certificate downloads without sign-in at `/inspect-proxy/ca.pem`. `JANUS_INSPECT_PROXY_CA_ROOT` names the root to hand out (Janus warns at startup when it is missing or does not sign the intermediate, because Node tools need the root), and `JANUS_INSPECT_PROXY_PUBLIC_ADDR` the address people put in `HTTPS_PROXY` (by default the host of `JANUS_PUBLIC_URL` with the proxy's port).
  - **Connect a tool** (under Access) walks each person through the certificate, creating a key and the settings for Claude Code, Codex, Gemini CLI and other tools, and shows their last 10 calls as a check.
  - Kubernetes: pass the `JANUS_INSPECT_PROXY_*` variables under `extraEnv`. The Helm chart in this repository does not publish the proxy port or mount the CA files; add them with your own Service and volume (or a chart override).
- **Built-in tool checks for coding tools.** Claude Code, Codex, Gemini CLI, Cursor and GitHub Copilot CLI can ask Janus through their own hooks before a prompt is sent, before a tool runs and after it ran, with no proxy: each tool sends the step to `/api/v1/hooks/<tool>` (`claude-code`, `codex`, `gemini-cli`, `cursor`, `copilot`) with the person's Janus key. Janus applies the group switch, Child Safety and the Security Gateway checks (a redact rule stops the step; Janus never rewrites it) and answers in each tool's own format. Device setup and Connect a tool write the settings: Claude Code managed settings (curl command hooks by default, or Claude Code's HTTP hooks when Janus has a public address), Codex `requirements.toml` or `hooks.json`, Gemini CLI `settings.json`, Cursor `hooks.json` and a Copilot CLI hooks file. Every check is listed under AI subscription tools → Activity (Source: Built-in checks); findings appear under Security → Violations. Cursor support follows Cursor's documentation and was not tried against the tool itself. Generated proxy settings also add Janus's own host to `NO_PROXY`.
- **The native Gemini API on `/v1beta` and `/v1alpha`.** Gemini CLI and Google's SDKs work with a Janus key (`GOOGLE_GEMINI_BASE_URL=<Janus address>`, `GEMINI_API_KEY=<Janus key>`): `models/{model}:generateContent`, `:streamGenerateContent` (server-sent events or Google's JSON-array stream), `:countTokens`, and the model list (the caller's granted chat models). The key is read from `x-goog-api-key`, `?key=` or `Authorization`. Calls take the same path as `/v1` (grants, rules, rate limits, routing, quotas, Security Gateway, metering) and errors are in Google's format. A model on a Gemini upstream gets the request as sent; any other model gets it translated to chat completions and back, including function calls and streaming, but Google's own tools (Google Search, code execution, URL context) are refused there and `thinkingConfig` is not translated. `countTokens` is an estimate and is never billed. Gemini CLI's `<model>-customtools` names are served by the base model.
- **Self-hosted image, video and speech engines.** Discovery now recognizes self-hosted media models instead of listing them as chat models: video (Wan, LTX-Video, CogVideoX, Mochi, HunyuanVideo), speech (Kokoro, Chatterbox, Orpheus, XTTS, Piper, F5, Fish Speech, Higgs Audio), speech to text (Parakeet, Canary, Qwen3-ASR) and images (Stable Diffusion, SDXL, SD3, HiDream, Kolors), and SGLang Diffusion's task type. A model type an administrator sets on the model's capabilities is kept by later discovery. Multipart requests (video jobs, image edits, uploads) are now measured by their fields; a video is measured by the seconds asked for, else frames ÷ fps, else the length the engine reports, else the length of the finished file. Speech to text is billed per audio minute when the model has a per-minute price line. The Self-hosted engines guide lists recommended engines, how to price them and their licenses.
- **Video jobs and kept files for self-hosted engines.** `/v1/videos` on a self-hosted video model becomes a Janus job: Janus answers with its own job id (the engine's id and address never reach the caller), follows the engine in the background (also across restarts and replicas), keeps the finished video, removes the engine's copy and bills once when it completes. Failed or cancelled jobs are not billed. Status, download, delete and the list are answered by Janus, for the creator only. Cloud providers' video jobs are relayed as before. Images asked for with `response_format=url` are kept and returned as a signed Janus link (`/v1/media/{id}`, valid 60 minutes by default). Kept files are deleted after 90 days, and past 2 GB per person or service token the oldest go first; a request is never refused for lack of room. Administration → Settings → General → Generated media changes these settings and shows the totals; people see and delete their files in Settings → Files.
- **ComfyUI upstreams.** The new ComfyUI upstream type serves workflow templates an administrator saves: the Export (API) JSON from ComfyUI, a map from request fields (prompt, size, seed, steps, frames, image and others) to node inputs, the output nodes, defaults and limits. Each template is a model, so grants, prices, quotas, routing, rules, Security Gateway and Child Safety apply as to any model; callers can never send their own graph. Templates serve `/v1/images/generations`, `/v1/images/edits`, `/v1/videos` (as a Janus job) and `/v1/audio/speech`. Saving checks the template against the engine and refuses custom nodes that read files, reach the network or run code unless "Allow unsafe nodes" is on (audited). Administration → Gateway → Upstreams → a ComfyUI upstream → Workflows has the editor (Suggest mapping, Check), a Test run, the engine's version, GPUs and queue, and two examples (SDXL text to image, Wan 2.2 text to video). A run past its timeout is removed from ComfyUI's queue and answered 504; a full queue answers 503. ComfyUI cannot delete files over its API, so Janus writes them under `output/janus` and `input/janus` for you to clean up.
- **Image safety.** Every picture in a reply (`/v1/images/*`, pictures in chat replies, Responses image calls, Gemini inline images) can be judged by a vision classifier (SystemOne) as safe, suggestive, sexual, sexual content involving minors, violence, self-harm or hate. Choose it under Safety & Security → Child Safety → Image and video safety (none by default). For children it is always on: anything but safe is blocked, a picture the classifier cannot judge is not shown, and without a classifier children cannot make pictures. For everyone else a Security policy can add an Image safety check (replies only, observe or block, per category; sexual content involving minors always blocks). A violation keeps the categories and a keyed fingerprint of the picture, never the picture.
- **Video safety.** Generated videos can be judged, with the same categories, by any model that takes video input (Gemini, or Qwen-VL, InternVL or LLaVA-OneVision on vLLM or SGLang), chosen in the same card. Janus video jobs are checked before the video is kept or linked (a blocked job fails with `policy.security_blocked`, nothing is kept, and it is still billed because it was made); provider videos are checked when downloaded through Janus. Each check is metered as an internal request. By default clips up to 12 MiB and 60 seconds are checked, with 120 seconds per check. Security policies get a Video safety check like Image safety.
  - **Children can make videos again** when their age range has Make videos on. The request is always checked by Child Safety first and refused when it cannot be checked; with a video classifier chosen the finished video is checked too, and "Require a video check for children" (on by default) withholds a video the classifier could not check.
- **Media quotas.** Quotas can limit what people make, per kind: pictures (images made, picture spend), video (videos made, video minutes, video spend), sound (read-aloud, music and sound clips made, sound minutes, sound spend) and transcription (minutes, spend). A request that would go over is refused before anything is made (429 `policy.quota_exceeded`, in plain words such as "This request needs 4 images, but only 3 images are left…"); afterwards what was actually made counts. Requests at the same moment cannot both take the last unit. A video job holds its share until it ends and gives it back if it fails or is cancelled. A media quota never stops text chat, and Chat's picture, video and music tools pass a refusal on to the model. Administration → Quotas → New quota groups the measures under Text and requests, Pictures, Video, Sound and Transcription, and limits show in their unit everywhere ("30 min", "$2.50", "20"). Counting starts at the upgrade.
- **Chat edits and combines pictures.** Ask in plain words ("make the sky purple", "put the dog from the first picture on the beach from the second") and the model uses the new edit_image tool on pictures in the chat, uploaded or made, with the chat's image model when it can edit, else the first organization image model that can. Edits take the normal gateway path (grants, metering, quotas, Security Gateway, Child Safety, image safety), count toward the four pictures per reply and follow the Create images switch. Whether a model edits, and how many pictures it takes, is a capability (Models → Edit → Capabilities → Image editing); OpenAI gpt-image models (up to 16 pictures) and dall-e-2 are known.
- **Image editing with xAI Grok Imagine.** Grok Imagine image models edit and combine up to 5 pictures, on an organization xAI upstream and on personal xAI plans; Janus turns an OpenAI-style multipart edit into the JSON request xAI takes.
- **Search past chats.** A new Chat tool, on by default, lets the model find your earlier chats by word or date, read them in full a page at a time, and open their files: documents as text, and pictures for models that see images (which edit_image can then use). Only your own chats are searched, never the chat you are in, deleted chats or temporary chats. Turn it off per chat in the Tools menu, or for everyone under Administration → Chat → Tools.
- **Reports, rebuilt for large organizations.**
  - **Fast over long periods:** an hourly summary of the request log, kept up to date in the background and filled in for past hours after the upgrade, answers whole hours, and only the partial hours at either end are read from the request log; a month of traffic takes about a second. The Exact precision choice in the builder still reads every request. Hours with too many different endpoints or client apps are read from the request log when a report groups by them, and requests recorded late are found and added by a background check of the last 7 days.
  - **A fair queue with progress:** a run is split into time windows and saved as each finishes, so it resumes after a restart instead of starting over, and runs are taken in turns between people. The run view shows the phase, a progress bar, rows read and time left, or the place in the queue and an estimated start, and keeps updating in a background tab. A failed run says why and offers a fix (Turn off comparison and run, Open in builder …); Retry shows only when it can help.
  - **A size check before running:** the builder shows a live size estimate, and a run that would read too much is refused at once with a suggested fix instead of failing later.
  - **Large results:** tables page from the server, with sorting and search over every row; Top N keeps the largest groups and adds an exact Other row. Downloads of large reports (CSV, Excel, PDF, JSON) are prepared once in the background and kept for 30 days (`JANUS_REPORT_EXPORT_TTL`).
  - **Builder:** calendar periods (this or last week, month, quarter, year), filters as chips with search on the server, Top N, calculated columns (up to 10 formulas over the report's metrics, such as cost per request), pivot tables for reports grouped by two fields (Table | Pivot, with CSV, Excel and PDF downloads), questions a saved report asks when it runs (team, model, period), and comparison with the previous period, the same period last year or a custom baseline, for every group, with the change in rates shown in points. Results gain charts and saved views; small dollar amounts show four decimals ($0.0042).
  - **Drill-down:** select a value in a result table to drill into it by another field (up to 5 levels, with breadcrumbs), edit a report filtered to it, or, for administrators, See requests opens the request log for that period and scope.
  - **Delivery and sharing:** a schedule can send each run to people, teams and groups by email (the file attached up to a size limit, otherwise a link) and to webhook destinations an administrator approved (Slack, Teams or JSON). Failed sends are retried, and a schedule that keeps failing pauses. A finished run can be shared with people, teams or groups for a limited time (7 days by default), and Shared with me lists what others shared with you. Administration → People & Usage → Report delivery holds the email settings, limits and webhook destinations.
  - **New report types:** spend forecast vs budget (spend projected at the average and the recent daily rate, against reporting budgets and cost spending limits, with at-risk flags), chargeback (spend by cost center, project or team, with an invoice-style PDF statement), security and safety findings (administrators), provider reliability against availability and latency targets, model migration impact before and after a change date, and unused credentials (administrators). Finance reports are not offered when costs are hidden.
  - **Template gallery:** templates grouped by category, with search. Administrators publish a saved report as an organization template (versioned and audited), and Use template fits a copy to each person's access. Duplicate copies any saved report or template.
  - **Report operations** (Administration → People & Usage): what is running and waiting, failures in the last 24 hours, how far the hourly summaries reach, and retention. Saved reports keep their earlier versions to view and restore. Report runs have Prometheus metrics and traces.
  - **Where reports run:** `JANUS_REPORT_WORKERS` (runs one replica executes at once, default 1; 0 keeps a replica out of report work), `JANUS_REPORT_MAX_CONCURRENT` (runs at once across all replicas, default 2), `JANUS_REPORT_SCHEDULE_SLOTS` (slots scheduled runs may take first, default 1), `JANUS_REPORT_RUN_TIMEOUT` (default 10 minutes) and `JANUS_REPORT_EXECUTOR` (`planner`, or `single` to go back to one query per run). With the Helm chart, pass them under `extraEnv`; to run reports in their own pods, run a second Janus Deployment with `JANUS_REPORT_WORKERS` above 0 and set it to 0 on the gateway pods.
- **Install Janus as an app.** Janus can be added to the home screen or installed from the browser, opens full screen, and opens to "You're offline. Janus needs a connection." without a network. On phones and tablets, signed-in people see a small Install Janus card from their second visit (on iPhone and iPad Safari, how to add Janus to the Home Screen); Not now hides it for 30 days, and it never shows in Chat or once Janus is installed. A new version installs in the background and offers Reload. Administrators turn the offer off with Offer to install Janus as an app in Administration → Settings → General → Feature flags (`offer_install_app`, on by default); adding Janus from the browser menu still works. Installing needs Janus served over HTTPS with a certificate the browser trusts. The app keeps only its own pages and never stores API, model, sign-in, file or streaming responses.

### Changed

- **Upgrading from 2026.11.2 runs migrations 0087–0105.** They add the inspecting proxy and tool check records (0087, 0088, 0090, 0091), the Subscription AI tools switch on groups (0089), kept files and media jobs (0092), ComfyUI workflows (0093), media quota columns on the usage log (0094) and the report tables (0095–0105). On a copy of a production database (23,000 requests) all of them took under half a second together.
  - 0094 adds three columns to the usage log and an index that starts empty; building it reads the usage log once, with usage writes waiting. 0096 adds an index to the hourly usage totals.
  - After the upgrade the hourly report summaries are filled in for past hours in the background; until they cover a period, reports read the request log as before. On PostgreSQL the fill runs in short, size-bounded steps.
  - **New environment variables:** `JANUS_INSPECT_PROXY_ADDR`, `JANUS_INSPECT_PROXY_CA_CERT`, `JANUS_INSPECT_PROXY_CA_KEY`, `JANUS_INSPECT_PROXY_CA_ROOT`, `JANUS_INSPECT_PROXY_PUBLIC_ADDR`, `JANUS_INSPECT_PROXY_HOSTS`, `JANUS_INSPECT_PROXY_UNKNOWN_HOSTS`, `JANUS_INSPECT_PROXY_FAIL_MODE`, `JANUS_REPORT_RUN_TIMEOUT`, `JANUS_REPORT_WORKERS`, `JANUS_REPORT_MAX_CONCURRENT`, `JANUS_REPORT_SCHEDULE_SLOTS`, `JANUS_REPORT_EXECUTOR` and `JANUS_REPORT_EXPORT_TTL`. None is required and none was renamed or removed. Unless `GOMEMLIMIT` is set, Janus now sets Go's memory limit to 85% of the container's memory limit.
  - **API changes:** `/v1beta` and `/v1alpha` are served instead of answering 501. `GET /api/v1/reports/runs` is paged (`{runs, next_cursor, has_more}`; administrators add `all=true` or `owner_user_id`), and a run's unset timestamps are `null`. `GET /api/v1/reports/options` reads the last 90 days by default (`days`), returns at most 200 values per field (`limit`) and searches with `q`. `GET /api/v1/me` adds `inspect_proxy` and `tool_checks`.
- **Claude Code works with a Janus key in `ANTHROPIC_API_KEY`.** `x-api-key` is accepted like a bearer token on `/v1/messages`, `/v1/messages/count_tokens` and `/v1/models`, and is removed before the request goes on, so a Janus key never reaches a provider. Errors there are in Anthropic's format. Claude Code's start-up check (`HEAD /api/hello`) is answered without sign-in, and every 401 and 403 from the gateway carries `x-should-retry: false`, so SDKs stop at once instead of retrying a refused key for minutes.
- **The request log names coding tools.** Claude Code, Codex, Gemini CLI and other known tools are named in the client app from their User-Agent when they send no attribution header, and the model the client asked for is now recorded on every request. Rejected keys now count in `janus_policy_rejections_total`.
- **Stopped requests are "Stopped", not errors.** A Chat reply someone stopped, or an API client that hung up, is recorded as 499 `request.stopped` with a neutral Stopped badge, instead of 500 or 503. Stops no longer count as errors in model health, error rates, upstream error metrics, pool failover or report success rates, and the request log has a Stopped filter. Existing rows are not changed.
- **Stop ends a Chat reply at once.** Stop shows as soon as you send, the reply turns Stopped immediately and the message box is free again, whichever server the reply runs on, also while a tool runs (reading a page, searching past chats) or a video is being made, which is then cancelled at the engine. Later turns know the reply was stopped, so the model does not answer the stopped question again. Files made before the stop stay.
- **Chat's tool activity says when a tool did not work** ("Couldn't edit the picture", "· 1 didn't work") or was stopped, instead of always showing it as done; a failed picture or file no longer counts as something the reply made.
- **Chat fits above the phone keyboard.** The message box sits right on the keyboard, the top bar stays in view, the newest message stays visible and the bottom tab bar hides while typing, also in the installed app.
- **The Security Gateway reads multipart requests by their text fields** (prompts of image edits, video jobs and uploads) and skips the uploaded file bytes, which it used to read as one text. Send-only addresses such as `noreply@…` (in Claude Code's own instructions) are no longer personal information.
- **Reports on SQLite read on their own connections**, so a long report no longer holds up metering, sign-in or background jobs. Report filters are applied in the database, and the comparison period is totalled with one query.
- **Pool health checks find more engines.** Besides `/health`, a pool member is checked at `/readyz`, `/healthz`, `/health/ready`, `/v1/health/ready`, `/system_stats` and `/v1/models`, so NVIDIA NIM, ComfyUI, LocalAI and engines without a health route can serve; the route that answers is remembered.

### Fixed

- Streamed replies from native Anthropic upstreams counted 1-hour prompt-cache writes twice (once as 5-minute writes), so input tokens and the cache-write cost were too high. Earlier rows are not changed.
- Reports over a busy organization failed at the 250,000-request limit even when filtered to one model or team, and "last 30 days" with comparison failed because of a busy period before it. A large comparison period alone no longer refuses a run.
- Report filter options failed with an error (or took up to 20 seconds) on large request logs; they now answer in well under a second.
- A report run started in a background tab stayed on "Waiting in queue" until the page was reloaded; a waiting run showed an elapsed time of billions of seconds.
- The executive summary's Errors and Success rate cards showed "No prior-period value" in compared reports.
- "Run now" in the Library showed a refused run as an error banner with no way forward; it now shows the size estimate and fixes, as the builder does. Report tabs fit one row on a phone.
- Self-hosted video jobs sent as multipart forms (vLLM-Omni, SGLang Diffusion) were recorded as unmetered at $0, image edits were counted as one image, and speech to text was never billed per audio minute.
- Images a self-hosted engine (such as LocalAI) returned as a link on its own internal host were passed on as that link, which callers cannot open and which disclosed the engine's address. Janus now fetches them and returns the image itself. Engines that refuse `response_format=url` (vLLM-Omni) now work with it.
- Renamed and managed image models were refused or sent under the wrong name on multipart requests such as image edits.
- A benchmark stopped part-way through a load level (at shutdown or its time limit) saved that level with the requests it never sent counted as instant successes. A level cut short is no longer saved.

## [2026.11.2] — 2026-11-17

### Added

- **Janus Chat is generally available.** Chat no longer needs `JANUS_CHAT_PREVIEW`: it is on for every new install and is turned on or off only in Administration → Chat. While an administrator has it off, Chat is hidden from the menu, and its pages (including shared chats) say it is turned off without calling the chat API; administrators get a link to Administration → Chat. `GET /api/v1/me` replaces `chat_preview` with `chat_enabled` (the instance switch) and `chat_available` (the switch plus any access restriction).
- **Janus knows what each model can do.** Every model records what it takes in (text, images, sound, video, files), what it gives back, how it thinks (whether it reasons by default, the levels it takes, how thinking is turned off, or that it cannot be), the parameter that limits output, settings it refuses, function tools and JSON schema output. Values come from the provider's model list where it says (Anthropic, xAI, OpenRouter, Mistral, Cerebras, DeepSeek, Moonshot, Fireworks, Groq, Gemini, Bedrock, Ollama, llama.cpp, TEI), from Janus's own measurement, or from an administrator, strongest last. Each value shows where it came from, and an unknown value is never guessed from the model's name. Administration → Gateway → Models → Edit → Capabilities lists one row per capability, with **Change** to set or correct it; people see what a model can do as badges and under "What it can do".
  - **Measuring:** when an administrator enables a chat model (a switch on Administration → Gateway → Models turns this off), with **Measure now** on a model, or **Measure enabled models** for all of them. Up to 30 tiny requests (a few hundred tokens, priced like any call and hidden from the request log) check thinking and how to turn it off, the levels taken, images, sound (a spoken number), video (a one-second clip), function tools, JSON schema and sampling settings. A value is recorded only when a reply proves it, so servers that ignore unknown settings leave it unknown instead of wrong. Models enabled before the upgrade are not measured on their own: the upgrade spends nothing.
  - **Requests are fitted to the model before they are sent:** a reasoning effort becomes the nearest level the model takes, `none` becomes the model's own off switch (`enable_thinking: false`, `think: false`, thinking disabled …), settings the model refuses are left out, `max_tokens` becomes `max_completion_tokens` where only that is taken, and function tools go through the Responses API where only that works. `X-Janus-Reasoning-Adjusted` and the request log say what changed. `/v1/models` adds `janus.reasoning_efforts` and `/api/v1/models` adds `thinking_off`. A refused setting no longer changes how a measured model is called for everyone; Janus measures it again instead (at most every six hours).
  - **Your own plans:** each person can set and measure what the models of their personal plans take, on the Subscriptions page (Measure counts against that plan and never runs on its own). What the plan vendor reports, and known defaults for each vendor's plans, fill in the rest. The Models page shows them under "On your own plans".
- **Chat's thinking setting follows the model.** It offers the levels the chosen model takes (Minimal to Maximum) and Off only where Janus knows how to stop the model thinking. A model that always thinks says so and names the level used instead. Chat's own background calls (naming, video descriptions) ask for no thinking.
- **Prices for more than tokens.** Beside its five token rates a model can carry price lines: per image (by quality, size or resolution), per second of video (by resolution and sound), per minute of audio, per 1M characters, per 1,000 pages, per request, and higher token rates once a prompt passes a threshold (the whole request is then billed at them, as providers do). Janus measures speech (characters), images (count) and video (seconds) and bills them with these lines. A measured request on a model with no line for its unit is recorded as measured with no price (`measured_unpriced`) and listed on the System page, never as free. New accounting values: `request_measured`, `measured_unpriced`, `billed_on_result`.
- **Price builder** (Administration → Gateway → Models → Edit → Prices): one list of lines such as "$4.00 per 1M input tokens when prompt over 199,999 tokens", each saying where its price comes from and when (the Janus price catalog and its version, Reported by the provider, or Set by you). **Change**, **Reset to automatic**, **Add line** (units for the model's type first); removing a price the provider or the catalog sets keeps it as Not charged after you confirm. Price history lists every change (`GET /api/v1/admin/models/{id}/price-history`).
- **Signed Janus price catalog.** Every release ships a signed catalog of prices per provider and exact model (OpenAI, Anthropic, Google Gemini, xAI, Mistral, Groq, DeepSeek, Together, Fireworks, Cerebras, Moonshot, and Anthropic models on Bedrock), each with the page and date it was read, plus defaults per provider and model type for media models. Discovery prices new and existing models from it; a chat model it does not list stays unpriced, never guessed. Which price applies, highest first: the provider's quote for the call, a price an administrator set, the price the provider's API publishes, the catalog entry for the model, the catalog default for its type.
  - **Daily refresh, off by default:** Administration → Settings → License & updates → Price catalog, or `JANUS_PRICE_CATALOG_REFRESH=daily`. `JANUS_PRICE_CATALOG_URL` points at your own copy (default `https://janusedge.com/pricing/catalog.json`), so one internal publisher can price many gateways. A download must carry an Ed25519 signature from a Janus key or a key in `JANUS_PRICE_CATALOG_KEYS`; `JANUS_PRICE_CATALOG_REQUIRE_SIGNATURE=false` turns the check off for offline sites. Only a newer catalog is applied, only to catalog prices, and each update is audited. `JANUS_OFFLINE` keeps the refresh off unless the URL is set. `janus-price-catalog` builds, signs and verifies catalogs.
  - **Keep aligned to Janus price catalog**, per model: an aligned model has no prices of yours and follows the catalog (or the provider's published price) as it changes. New models start aligned; setting a price turns it off after asking. **Reset to Janus price catalog** shows every line before and after, then clears your prices and applies the catalog. Both work on many models at once from the Models list.
- **Prices providers publish are read in full.** Discovery reads what xAI, OpenRouter, Together and Cerebras publish: long-prompt rates, xAI image prices by quality and resolution, OpenRouter cache-write prices and per-request fees. What it cannot express (time-of-day prices, per-search fees) is named in a warning, not guessed.
- **Pricing accuracy** (Administration → Gateway → Models → Pricing accuracy): Janus's own price beside every cost a provider quoted, by provider, by model and for the furthest-off calls, with links to fix the prices and to the request. Older quoted calls are filled in from price history after startup. The billed cost never changes.
- **Batch and fine-tuning jobs through Janus.** `/v1/batches` checks every line of the input file against the caller's grants and the Security Gateway before the batch is sent (up to 50,000 lines and 200 MB), and is metered per model when it finishes: the provider's quotes when every result carries one, otherwise half the model's prices. `/v1/fine_tuning/jobs` checks the grant and that the files are the caller's; trained tokens are recorded. Only the job's owner can read or cancel it.
- **Model response charts.** Administration → Overview adds Average time to first token, Average output tokens and Cache hit rate per model, with a picker for up to eight models. Each model's pop-up on the Models page shows the same three for the last 7 days with a small trend line (`GET /api/v1/models/{id}/performance`).
- **LDAP sign-in with short names.** Administration → Settings → Sign-in → Directory gains **Default domain** and **Windows domain name** (derived from the default domain when empty), so `jdoe`, `jdoe@corp.example.com` and `CORP\jdoe` sign in as the same person and share one lockout count. With a directory on, the sign-in form asks for "Email or user name" and shows who you will sign in as; directory Test shows the name it searched for.
- **Re-issue a token** under the same name and team, revoking the old one at once or keeping it (API tokens page; `POST /api/v1/tokens/{id}/reissue`, from a signed-in browser only).
- **Find repeats of a match.** A Security Gateway violation offers "Show every match of this same text" (`?match=` on the violations API).
- **Compose bundle for one server and a small team.** Each release attaches `janus-compose-bundle-<version>.tar.gz` (listed in `SHA256SUMS`, unpacks to `janus-compose/`): Janus and PostgreSQL 16, both pinned by digest, HTTPS from Janus itself with a self-signed certificate (or your own, or Let's Encrypt through an optional Caddy container). `setup.py` writes `.env` once (mode 0600, never overwritten), creates the first administrator over loopback before the port is published, and installs certificates; `backup.sh` and `restore.sh` back up and restore the database with its key. See `deploy/compose/README.md`.
- **A content security policy for the console**, report-only by default: `JANUS_CONTENT_SECURITY_POLICY=enforce` enforces it, `off` sends only the framing rules. Browsers report what would have been refused to `POST /csp-report`, logged one bounded line each.

### Changed

- **Upgrading from 2026.11.1 runs migrations 0075–0083, 0085 and 0086** (there is no 0084).
  - 0082 and 0083 change the usage log. 0082 adds two columns that nothing reads (they are removed in a later release) and fills them in one transaction; on a test database with 1.3 million usage rows it took about 18 seconds, with usage writes waiting. 0083 is data only: on Anthropic and Bedrock rows with cache tokens it makes input tokens the whole prompt (below), in the request log and the hourly rollups, with row locks only; about 10 seconds on the same database. Billed cost is not changed.
  - 0085 adds a column and a partial index to the usage log (about 2 seconds on the same database). 0075–0081 add stored-object owners, a violation index, model capabilities, price lines, measured units and plan capabilities; they are quick.
  - Migration `0086_chat_generally_available` turns Chat on once for any install that saved it off during the preview; only that switch changes (access restrictions, tools and other Chat settings stay as saved), and it never overrides a later choice to turn Chat off. `JANUS_CHAT_PREVIEW` is ignored; if it is still set (environment, `.env`, Helm `extraEnv`), Janus logs a warning at startup — remove it. Chat API calls made while Chat is off now return 403 instead of 404.
  - **Prometheus:** `/metrics` is served only on its own port, `JANUS_METRICS_ADDR` (default `:9464`; `off` turns it off), never on the main port. Point scrapes at port 9464. The Helm chart opens it as the `metrics` container and Service port (`metrics.enabled`, `metrics.port`) and its ServiceMonitor now scrapes that port; with `docker run` or Compose the port is not published, so publish it only to your monitoring network.
  - A proxy in front of Janus must pass `GET /chat/preview-frame` and `POST /csp-report`.
  - **Helm chart 2026.11.2:** new `metrics.enabled` (default `true`) and `metrics.port` (default `9464`); `JANUS_METRICS_ADDR` is chart-managed. The chart and Compose bundle pin `ghcr.io/torvanis/janus:2026.11.2` by digest. On an existing Linux server run `sudo janus-ctl upgrade --version 2026.11.2`.
  - `deploy/compose.yaml` (the SQLite example that built from source) is removed and no longer copied into the binary archives; use the Compose bundle, or `docker run` with SQLite for a quick look.
  - **API changes:** `GET /api/v1/me` replaces `chat_preview` with `chat_enabled` and `chat_available`. The reset-to-catalog endpoints no longer take `dry_run` (refused with 400); use `GET /api/v1/admin/models/{id}/pricing/catalog-preview` and `POST /api/v1/admin/models/pricing/catalog-preview`. `GET /api/v1/admin/ratecards/reference` and `POST /api/v1/admin/ratecards/apply` are removed; the price catalog replaces them (`GET /api/v1/admin/price-catalog`). Chat model settings no longer store image, sound and video answers (still accepted, ignored).
  - **New environment variables:** `JANUS_METRICS_ADDR`, `JANUS_CONTENT_SECURITY_POLICY`, `JANUS_PRICE_CATALOG_REFRESH`, `JANUS_PRICE_CATALOG_URL`, `JANUS_PRICE_CATALOG_REQUIRE_SIGNATURE`, `JANUS_PRICE_CATALOG_KEYS`.
  - Provider files, video jobs, stored responses and vector stores created before this release, or outside Janus, are no longer reachable through Janus; create them again through Janus if they are still needed.
  - Changing the server of an upstream, the directory, an identity provider or the storage bucket now asks for its secret again.
- **Input tokens are the whole prompt, for every provider**, as providers bill them: fresh input plus cache reads plus cache writes. Anthropic and Bedrock used to record only the fresh part. Input-token quotas, Input tokens tiles, the request log, exports, metrics, reports and OpenAI-format `prompt_tokens` from Claude models now count the whole prompt; each part is still billed at its own rate, so costs are unchanged. Cache hit rate is cached tokens ÷ input tokens everywhere.
- **A provider's quoted cost is the call's cost.** When a provider states what a call cost (xAI, OpenRouter, Requesty, Perplexity, DeepInfra, a LiteLLM proxy), that exact figure is recorded, over Janus's prices and over prices an administrator set, for chat, Responses, embeddings, images, video, decisions, classifiers and batch results. The request log says "Cost quoted by" the upstream, and quoted calls to routers are no longer reported as unpriced.
- **xAI reasoning tokens are recorded as output tokens**, as xAI bills them (it reports them outside the completion count). Output token counts, output-token quotas and speed for Grok models are now right; quoted costs are unchanged. Earlier rows cannot be corrected.
- **Header policies apply to every call Janus makes to an upstream:** model discovery and Refresh models, health and pool checks, capability measurement, classifiers, decision requests, routing evaluation and job status checks, plus Janus's own sign-in, token renewal and model-list calls to personal-plan providers. A policy can now carry the access token a proxy in front of the upstream requires. Policy headers go only to the upstream's own host.
- **Chat takes attachments by the model's capabilities.** Administration → Chat → Models no longer has Sees images, Hears sound and Sees video; set or measure them on the model instead (Models → Edit → Capabilities). Saved answers move to the models at upgrade. A model with no recorded answer gets a transcript or a description instead of the file; Chat never guesses from a model's name.
- **Security Gateway policies read every API and every part of a request and reply**, not only chat messages: system text, tool definitions and results, Responses, completions, embeddings and Anthropic replies, buffered and streamed. Redaction works on every JSON request, and batch lines are checked when the batch is created. Existing policies may match more; run a new one in observe first.
- **Header values in the request log are stored only when chosen.** Installs that never saved a header logging setting now record header names only; choose Names and values under Header policies to keep values.
- **Chat previews have no network access.** A previewed page or SVG cannot reach any host, and a notice names what was stopped. Pages that load libraries from another site must be downloaded to run.
- **Stricter request reading.** A body that names its model twice, in another letter case, or under a non-JSON content type is refused with 400; `X-Janus-Model` and `?model=` apply only when the body names no model. Only known paths under `/v1` are forwarded (others get 404), and a stored provider object is reachable only by whoever created it. Calls that only manage stored objects are no longer billed.
- **Password and two-factor changes need a signed-in browser**, not an API token. An account that signs in through an identity provider gets a first password only from an administrator, in People.
- **A provider that redirects a call to another host gets an error** (downloads that redirect to a storage host still work). A non-streamed request that times out on a pool is no longer retried on the other members.
- **Models you can use, easier to scan.** Cards lead with health, name, provider, what the model does and one row of price, context and speed; live figures moved to the model's pop-up. Managed models open their own pop-up with their current target and price. New sorts: cheapest, fastest, most used.
- **Models on a turned-off upstream are hidden** from people's model lists, the Chat picker and `/v1/models`, and a managed model shows only while one of its targets can serve. A request to one says the upstream is turned off. Turning the upstream back on restores everything; grants are untouched.
- **Revoked tokens older than 7 days are hidden** on API tokens and Administration → Service tokens, with **Show all revoked**.
- **Administration menu:** Requests moved to People & Usage and Audit log to Safety & Security; the Activity section is gone.
- **Delete upstream** shows one list of what changes (models that turn off, managed models that break, each with a Fix link), and the name must be typed only when something in use would break.
- **Every screen size:** tables scroll inside a window-high frame with the header in view, row actions fold into a More actions menu on phones, cut-off text always has a tooltip, tabs and filters wrap instead of hiding options, the top bar and Chat fit narrow windows, touch screens get larger controls, and very wide screens show more columns.
- **Upstream tables show the provider's name** (vLLM, llama.cpp, OpenAI …) instead of the adapter type.

### Fixed

- Opening a model's editor no longer sends a write request to preview the catalog prices; a failed preview shows the reason and **Try again** at once, and refused requests across the console show their error at once instead of retrying.
- The Last 7 days and Last 30 days filters on Security Gateway violations returned an error.
- Row-action tooltips were hidden behind sticky table headers.
- The sign-in notice now fits short windows and says when to scroll, so its button is always reachable.
- The sign-in page no longer flashes "Checking your identity provider"; it shows only when the check takes longer than 400 ms. Opening setup after it is done says "Setup is already complete. Reload the page and sign in." The Helm chart README explains installing on kind, k3d or a cluster without registry access.
- Gemini 2.x requests that carried a thinking level with sound, video or a Google-run tool failed with 400.
- xAI video cost, reported when the finished job is fetched, was recorded as $0.
- Security Gateway matches were lost when the provider then failed.
- Thinking could not be turned off on Ollama models (the wrong switch was assumed).

### Security

- Fixes from the November security review:
  - A disabled or deleted administrator kept admin access in an open browser tab. Disabling or deleting an account now ends its sessions.
  - Starting two-factor setup again switched off an existing second factor without the password, and two-factor codes could be guessed without limit. Both are closed; wrong codes count toward lockout.
  - A caller granted one model could have the provider run another, by naming them in different places in the request.
  - An API token could set a first password on its account and receive a browser session.
  - Any caller on a shared upstream could list, read and delete files, batches, stored responses and video jobs other callers had stored at the provider, and reach provider endpoints Janus does not know.
  - Secrets written with JSON escapes passed the Security Gateway, and redaction was reported but not applied outside chat messages. A person could also hide text from Chat's model-backed checks by typing it as a transcript.
  - A provider redirect could send the organization's key and a prompt to another host.
  - A small crafted PDF kept a CPU core busy until restart.
  - An address of the form `/\host` redirected away from Janus after sign-in.
  - A sign-in completed at the identity provider could be finished in another person's browser; it now works only in the browser that started it.
  - An administrator could send a stored secret to a server of their choice by changing only the address.
  - Violation match hashes are keyed (HMAC-SHA-256), so short matched text cannot be recovered from them. Older rows keep their old hash and do not link to new ones.
  - Caller-chosen request IDs are kept only when they are 1–128 letters, digits and `. _ : -`; the request CSV export neutralizes spreadsheet formulas.
  - Anonymous documentation feedback is size- and rate-limited.
  - An API update that left out a Security Gateway policy's capture setting turned capture on.
  - Downloading a troubleshooting capture is audited (`troubleshooting_capture_downloaded`).
  - Any caller could change how a model is called for everyone by provoking a refusal; for a model Janus has measured, a refusal now fixes only that request.
- Every response carries `X-Content-Type-Options: nosniff` and refuses framing; HTTPS deployments also send HSTS.
- Built with Go 1.26.11 (GO-2026-6859 in `net/http`).

## [2026.11.1] — 2026-11-07

### Added

- **Janus FIPS edition.** The same source built with the Go Cryptographic Module v1.0.0 (CMVP certificate #5247) in approved mode, published as `ghcr.io/torvanis/janus:<version>-fips` next to the default image, plus `janus-fips_<version>_linux_<arch>.tar.gz` binaries and `janus-fips-container-image-<version>-linux-<arch>.tar` offline images on the release. A FIPS edition binary refuses to start unless it links that module with FIPS mode on; `janus --fips-status` prints the edition, the module and the features it restricts (TOTP with SHA-1, LDAP skip-verify, the evaluation sign-in, encrypted PDF attachments, untrusted TLS). The FIPS edition is a Business feature and refuses SQLite.
- **STIG profile: `JANUS_STIG_PROFILE=true`.** One switch that puts Janus into its documented configuration for the DISA Application Security and Development STIG (Business): offline (no update check or license sync), 913-day audit retention, HMAC-SHA-256 TOTP, hard revocation checking, the STIG security settings below as a floor, and administrative changes that fail closed when their audit record cannot be written. Unsafe settings (plain HTTP, SQLite, the evaluation sign-in, LDAP skip-verify, untrusted upstream TLS, phoning home, a shorter audit retention) stop startup with a named error. A `stig profile` line at startup and Administration → Settings show what is in force. It supports your ATO; it is a configuration, not a certification.
- **Security settings** (Administration → Settings → Security), one page saved together and audited. The defaults keep Janus as it was; **Apply DoD STIG values** fills in the STIG values to review and save.
  - **Sessions:** idle sign-out for people and for administrators in minutes, the longest session, and sessions per person (a new sign-in ends the oldest). The app's own refreshes do not count as activity, and a minute before the limit the person is warned and can stay signed in.
  - **Sign-in notice:** a customizable notice (or the DoD Notice and Consent Banner) that must be acknowledged before any sign-in method; the server refuses a sign-in without it.
  - **Lockout:** after a set number of failures within a window, the sign-in name is locked for a time or until an administrator unlocks it (**Locked now**). Covers Janus passwords and directory sign-in.
  - **Passwords:** minimum length, upper case, lower case, digit and special character, characters changed, remembered passwords, and minimum and maximum age (an expired password is changed at sign-in). Password forms show the rules.
  - **Audit forwarding to syslog or a SIEM:** every audit record over UDP, TCP or TLS, as RFC 5424 or CEF, with **Send a test event**. Records queue and never slow a request, and they always stay in Janus too.
  - **Smart card (CAC/PIV) sign-in:** the certificate comes from Janus's own TLS listener or from the proxy in front of it (X-Forwarded-Client-Cert, escaped PEM or base64, trusted proxies only). It must chain to an authority under Settings → Certificates and pass the revocation check, and is matched by UPN, email or DoD ID number (EDIPI), or a card identity set on the person in People. Administrators can be required to use a card.
- **Sign-in and access audit records.** Sign-in, sign-out, failed sign-ins, lockouts, unlocks, time-outs, notice acknowledgments, expired passwords and refused requests (`access_denied`: a signed-in person refused a permission, or an API token that does not work; at most one per person, address and path per minute) are recorded with the source address and outcome. The Audit page filters by kind, outcome, address, action, resource, person and time, searches, and sorts by any column; the CSV export follows the filters.
- **One outbound trust store** (Administration → Settings → Certificates). Every outbound TLS connection (providers, OIDC, LDAP, S3, webhooks, SMTP, OTLP, web search and page reads) verifies against the system roots plus the DoD PKI root CAs (`JANUS_TRUST_DOD_ROOTS`, on by default in the FIPS edition), `JANUS_CA_BUNDLE`, a directory of certificates rescanned every 30 seconds (`JANUS_CA_DIR`) and certificates uploaded in the app. An upstream can be set to allow an untrusted certificate for its host only (refused by the FIPS edition and the STIG profile).
- **TLS revocation checking** (`JANUS_TLS_REVOCATION=soft|hard`, off by default, hard in the STIG profile): stapled OCSP, then the OCSP responder (`JANUS_OCSP_RESPONDER` for an enclave responder), then the CRL, for every certificate in the chain.
- **Listener TLS.** `JANUS_TLS_REQUIRE=true` refuses to start unless Janus serves TLS itself. `JANUS_TLS_SELF_SIGNED=true` generates a self-signed certificate shared by every replica, for testing or while an issued one is on its way (Download and Regenerate under Settings → Certificates). An issued certificate (`JANUS_TLS_CERT_PATH`/`JANUS_TLS_KEY_PATH`) is reloaded when the files change.
- **Which web pages chat models may open** (startup options, off by default): `JANUS_WEB_ALLOW_PRIVATE` opens private networks and internal names for offline networks; `JANUS_WEB_ALLOW_NETWORKS`/`DENY_NETWORKS`, `JANUS_WEB_ALLOW_DOMAINS`/`DENY_DOMAINS`, `JANUS_WEB_ALLOW_PORTS`, `JANUS_WEB_HTTPS_ONLY`, `JANUS_WEB_PROXY` (every read through the proxy) and `JANUS_WEB_TLS_TRUST` (`custom` or `custom-only` use the trust store). This server, link-local and metadata addresses are never opened. Administration → Chat → Tools shows the policy in force.
- **Models read files made earlier in the chat.** A reply's files are described by their real kind and name in the history, small text files are included in full, and a new `read_file` tool opens any text file on the conversation (made earlier or uploaded) by name, in pages.
- **Models can ask you a question** (`ask_user`). Instead of guessing, a chat model can ask up to four multiple-choice questions; the reply ends with a card (the first choice marked Recommended, with an optional typed answer) and your answer continues the conversation. On by default; off in Administration → Chat → Tools or per chat. Not used in Compare or deep research.
- **Chats are named in the background, and administrators choose by which model** (Administration → Chat → Tools → Chat names). A chat is named once, after three replies or once it has been quiet for 10 minutes (it used to be right after the first reply). By default the model that wrote the last reply names it, so the conversation goes nowhere new. An administrator can pick one model for every chat (it gets only what the person typed, trimmed; never replies or files; never a chat the Security Gateway had any finding on; people don't need access to it, since naming is a system task billed to the chat) or turn naming off. Naming asks the model not to reason, so reasoning models answer in a few tokens. Renamed and temporary chats are left alone. `JANUS_CHAT_AUTO_TITLE` now only sets the starting choice.
- **Header policies** (Safety & Security → Policy rules → Header policies): remove, set or add request headers per upstream and per personal-subscription provider. Credentials and provider identity headers always stay Janus's own.
- **Headers in the request log:** what the caller sent, what the provider received and what the policy changed, with sensitive values masked (names and values, names only, or off).

### Changed

- **Upgrading from 2026.10.5 runs migrations 0071–0074** (header policies, the trust store, the security settings, chat naming). 0074 marks existing chats as already named, so nothing old is renamed or billed. 0073 adds the source address and outcome to the audit log with two indexes; on PostgreSQL it takes a few seconds per million audit rows.
- **Edge and proxy headers are no longer forwarded to providers** (`cf-*`, `X-Forwarded-*`, `Forwarded`, `X-Real-IP`, `True-Client-IP`, `CDN-Loop`, `Via`, …) through the built-in default header policy; unassign it to restore the old behavior.
- **Stronger cryptography in every build:** AES-256-GCM with module-drawn nonces (stored data is unchanged and still readable by older versions), PBKDF2-HMAC-SHA-512 password hashes (bcrypt hashes upgrade at the next sign-in), HMAC-SHA-256 recovery codes, a TLS 1.2 floor on the listener and a health probe that verifies the listener certificate.
- **Audit export (CSV) is available in every edition.**
- **American English** across the interface, documentation and messages.
- **Administration menu:** section titles stand apart from their pages, with an open/closed arrow; Settings sits with Chat at the top; Policy rules has Blocking rules and Header policies tabs.
- **Upstreams:** a failing upstream shows its error and when it was last checked in its own row, instead of a separate panel below the list.
- **The Helm chart is versioned with Janus:** `janus-helm-chart-2026.11.1.tgz` for Janus 2026.11.1 (previously `0.2.x`). Resource names and selector labels are unchanged, so `helm upgrade` from 0.2.x works. FIPS edition: `--set image.tag=2026.11.1-fips --set image.digest=` (or its digest).

### Fixed

- **Team leads and moderators can manage their team again, and people can ask to join a team.** Adding members, deciding join requests, roles and leaving had moved to Administration, where only organization administrators could reach them. They are back on each team's page under Teams, and My teams has a Find a team panel to request membership in listed teams.
- A personal subscription is no longer marked "reconnect" after one refused check; Janus renews the access token once first.
- Files a model made (code, documents, reports, video, music) were described to later turns as "images", so another model could not read them.
- A browser tab left open after its session ended kept polling and wrote an `access_denied` audit record every minute. The app now stops at the first refusal, and not being signed in is no longer an audit event.
- Plan usage bars on Subscriptions lost their color between 70% and 89%; several other borders and panels used style names that did not exist.

### Security

- Release binaries and images are built with Go 1.26.10 (2026.10.5's standalone binaries used 1.26.7).
- Edge identity headers such as `Cf-Access-Jwt-Assertion` and the caller's address no longer reach AI providers.
- Smart-card certificates are trusted only from the authorities you configure, never the operating system's public roots.

## [2026.10.5] — 2026-10-30

### Added

- **Janus Chat (preview; turn on with `JANUS_CHAT_PREVIEW=true`).** Signed-in users get a Chat page. Every message goes through the normal gateway path, so grants, quotas, security policies, Child Safety and routing apply, and it is metered like API traffic (request log client `janus-chat`, with tokens, cost and speed on each reply). Chat bills to the "Working under" selection. Messages, instructions and files are stored encrypted, and administrators cannot read anyone's chats.
  - **Conversations:** a history rail grouped by Today / Yesterday / Previous 7 and 30 days, with rename, pin and delete; streaming replies with Stop, edit and regenerate as branches; replies keep generating if the tab closes (a reply cut off by a restart is marked interrupted). The thread follows a reply only while you are at the bottom; **Jump to latest** brings you back. Shortcuts: Ctrl/Cmd+Shift+O new chat, Esc stop, / jump to the message box.
  - **Formatted replies:** markdown with tables, task lists and footnotes; highlighted code with Copy, wrap, line numbers and Download; math and mermaid diagrams. HTML in a reply is shown as text and remote images load only on click. A complete HTML page or SVG shows as a file card with Preview (sandboxed, no access to Janus), Download and Copy.
  - **Message bar and Tools & models tray:** the bar is attach · model · **Tools** · send; who pays is under the box. The tray holds Deep research and Compare for the next message, this chat's tool switches, who pays, and **Your models** (your own chat, image, video and music models, used as defaults in every chat). The model picker lists only chat models, grouped by the categories, chat names, descriptions and Recommended badges administrators set, with a search box once there are many.
  - **Instructions and thinking:** the chat settings hold instructions for this chat, your own instructions for every chat, a Thinking choice (sent as `reasoning_effort` and fitted to the model), and Memory. Temporary chats are never listed or searched and are removed once idle (a day by default; Administration → Chat sets 1 hour–30 days). Short notes under a reply say when auto-routing or a fallback answered, when Janus adjusted the thinking level, and when a security policy flagged, redacted or stopped it.
  - **Saved prompts, sharing and export:** type `/` to insert a saved prompt (with `{{variables}}`); share a read-only snapshot with anyone signed in to this Janus (audited, revocable); export as Markdown, JSON or PDF. The box estimates the next message's input tokens and cost, and warns when a quota is close to its limit.
  - **Search and titles:** search your chats by whole words (only keyed, per-user word hashes are stored; rebuild with `POST /api/v1/admin/chat/reindex` after changing the encryption key). The chat's model names each conversation (`janus-chat-title` request; turn off with `JANUS_CHAT_AUTO_TITLE=false`). When a conversation outgrows the context window the oldest messages are left out and the thread says how many.
  - **Attachments:** images (PNG, JPEG, GIF, WebP), documents (PDF, Word, text, Markdown, CSV, JSON, YAML, HTML, logs, code — converted to text), sound (MP3, WAV, M4A, OGG, FLAC, AAC, Opus) and video (MP4, MOV, WebM). Files are checked by their bytes; up to 10 per message, each up to `JANUS_CHAT_MAX_UPLOAD_BYTES` (20 MiB, never more than the file storage limit). A model that cannot hear or watch gets a transcript or a video description instead, made once and reused. Unsent files are removed after a day.
  - **Files from the model:** any tool-calling model can hand you a real file (code, pages, documents, CSV/JSON), shown as a file card with Preview, Download and Copy and deleted with the chat.
  - **Compare** (in the tray): up to two more models answer the same message side by side with their own time and cost. The first model picked is **Preferred** and the conversation continues from its answer; **Prefer this answer** under another reply continues from that one instead.
  - **Memory:** tell the assistant to remember something and later chats use it (encrypted, owner-only). The chat settings list, edit and delete memories and have an off switch; temporary chats never use it.
  - **Deep research** (in the tray): the model plans, searches up to 20 rounds, reads the most relevant pages and writes a cited report, saved on the reply as a Markdown file.
  - **Images, video and music:** ask any chat model for a picture, video or song. Images use the organization's image model or your plan's; video uses Grok Imagine, Veo or Sora and music Google Lyria. Each is its own metered request. Results are kept in Janus's encrypted file storage, visible only to their owner, and deleted with the chat.
  - **Personal subscriptions:** models from your own plans appear under "Your subscriptions" and are paid by that plan (recorded at $0 and still metered). `GET /api/v1/models` returns them as `personal_models`, with `janus.modalities`.
- **Administration → Chat.** **General:** turn Chat off for everyone (nothing is deleted), default model, instructions sent first in every chat, empty-screen suggestions, temporary-chat retention, and switches for share links, export and personal plans. **Models:** which granted models show in Chat, with category, order and Recommended badge, and **Sees images**, **Hears sound** and **Sees video** per model. **Tools:** tool switches, search service, image, video, music, transcription and video-description models, Memory. **Who can use Chat** (Business): everyone or chosen groups, teams and people; administrators always keep access.
- **Chat names on grants.** A grant can give a model a chat name and description; the most specific grant wins and reports keep the real name.
- **Reports by who paid.** Reports can group by `billing_source` (the organization or a personal plan).
- **Provider-run tools, in Chat and through the gateway.** On by default; off for everyone in Administration → Chat → Tools, or per chat in the Tools tray. A model gets only the tools its provider really runs. Janus never runs code itself.
  - **Claude:** web search, reading web pages and running code, citations kept ($10 per 1,000 searches counted).
  - **Gemini 3 and newer:** Google Search grounding, reading web pages and running code through Gemini's native API ($14 per 1,000 searches).
  - **OpenAI and xAI:** web search (and X search for Grok) and running code in the provider's sandbox; xAI's exact cost, search fees included, is metered.
  - `/v1/chat/completions` accepts the generic tool types `web_search`, `x_search`, `web_fetch` and `code_execution`; activity and citations come back as `janus_activity` and `annotations`. A model whose provider runs none is refused with a clear 400.
- **Read web pages with any chat model.** Models without their provider's reader use Janus's own. Public internet only (private, loopback, link-local and cluster addresses are refused by name, after DNS and on every redirect); up to 5 MB fetched and the first 30,000 characters read; the page is cited under the reply and marked to the model as information, not instructions.
- **Web search for every other model** (vLLM, llama.cpp, Ollama…) through SearXNG, Brave Search, Exa or Tavily, set up in Administration → Chat → Tools with a **Test search** button (off by default; keys stored encrypted and never shown again). `JANUS_CHAT_SEARCH_SEARXNG_URL` turns it on once at startup with a SearXNG you run next to Janus.
- **File storage** (Administration → Settings → General → File storage): the database (default) or any S3-compatible bucket, with Test connection. Files are encrypted by Janus before they are stored. Fix the choice with `JANUS_STORAGE_MODE` and `JANUS_S3_*` (in the Helm chart, under `extraEnv`). Troubleshooting captures go to object storage when file storage is S3.
- **Child Safety (every edition).** Administration → Safety & Security → Child Safety protects children on the gateway. Rules attach to the child (directly or through a team) and cover every model they can use, personal plans and future models included.
  - Age ranges Little kids, Kids and Teens, plus your own copies. Six categories (feeling low, not suitable for children, getting around parental controls, personal information, homework done for them, homework learning) are each Off, Answer appropriately or Block, with editable instructions. The critical safety categories always block.
  - Tutor rule: while homework is answered appropriately the model never gives the final answer and only says whether the child's own answer is right; a reply that gives it away stops with a short note.
  - Feeling low set to Block (and self-harm, always) answers with a kind message pointing to a trusted adult and the 988 Suicide & Crisis Lifeline, and administrators are notified.
  - Children can use chat (chat completions, completions, embeddings). Each age range has **What they can make** switches (Make pictures, Make videos, Make music, Turn speech into text), all off by default; when one is on, the child's request is checked first. Replies are checked paragraph by paragraph as they stream. An optional per-range model block-list hides models from the child.
  - The safety model is any decision model (hosted Jev recommended; Clef, Clef-Flash or Nimble for local) or a Llama Guard model. Without a working one, Child Safety fails closed and shows **Not protecting**.
- **Classifiers read follow-ups in context.** Auto-routing, Usage insights and Child Safety judge the latest message with the recent conversation as context (the last six messages, assistant replies cut to 300 characters). "Keep going" on a hard coding task stays hard coding; first messages are classified as before. On hosted Jev with 20 follow-up and topic-switch conversations, the category was right 17 times (was 8) and the difficulty 10 of 11 (was 4). Security guards still judge the new turn alone.
  - Sticky routers keep the conversation's model, but thinking that scales with difficulty is set from each turn (the last level if that fails).
  - Usage insights' default text is "Latest message, with recent conversation"; settings on the old default move to it.
  - Try routing takes an optional earlier conversation.
- **New alert triggers:** "Pool member taken out of rotation", "Personal subscription needs reconnecting" (sent to the subscription's owner), "License expiring or expired" and "Chat replies failing" (at most once per model every 15 minutes).
- **Rate limits for one service token.** A rate limit can apply to a single service token, so a looping integration can be throttled without affecting people.
- **Deleted people are held for 30 days.** Deleting a person (in People or from your directory) keeps their chats, files, memories, saved prompts, chat settings, share links and personal subscriptions for 30 days, then deletes them. People shows "Deleted — held until <date>", with **Restore** and **Delete content now**. Restoring the person, or your directory provisioning them again with the same user name, email or external ID within the 30 days, brings everything back.

### Changed

- Helm chart 0.2.2: the image pin moves to 2026.10.5; values and rendered names are unchanged.
- **Upgrading from 2026.10.4 runs migrations 0054–0070.** Migrations 0065 and 0069 add indexes to the usage log; on PostgreSQL each takes a few seconds per million rows, and request-log writes wait while it builds.
- **Administration menu regrouped:** Overview and Chat at the top; Gateway (Upstreams, Models, Managed models, Auto-routing, Grants, Service tokens); People & Usage (People, Quotas, Usage insights); Safety & Security (Security, Child Safety, Policy rules, Alerts); Activity (Requests, Audit log); Settings. The brand and live readout stay in place while the menu scrolls; sections fold and remember your choice.
- **Dashboards load progressively:** the page shows at once and each chart fills in as its data arrives.
- **Removing an administrator group takes access away at once.** Removing an administrator group, or taking someone out of one, removes group-granted administrator access immediately instead of at the person's next sign-in.
- **Alert severity works:** a rule's Severity is the lowest severity it sends by email or webhook ("Critical" sends only critical alerts, "Info" sends everything; recovery notices always go). The in-app inbox still receives every alert.
- **Child Safety blocks models by model, not by name**, so renaming an alias or a model's display name keeps it blocked. Blocks saved by name are converted automatically.
- **A Chat reply counts once** toward per-minute rate limits and request-count quotas, however many calls it makes (tool rounds, deep research, images, video, music, titles). Tokens and cost still count for every call. Each Compare model's answer counts once.
- **Chat requests carry the browser's address.** Chat's requests carry the browser's address, forwarded address (through trusted proxies only), user agent and headers, so policy rules on IP, forwarded address or headers apply to Chat and the request log shows where Chat traffic came from.
- **The request log names Chat's extra calls:** `janus-chat-tool` (tool rounds), `janus-chat-research` (deep-research rounds), `janus-chat-media` (images, video, music, transcripts, descriptions) and `janus-chat-title`. Usage insights classifies only the message you sent, not these extra calls.
- **The docs say plainly what troubleshooting captures keep:** requests exactly as sent, before Security Gateway redaction and including messages from people covered by Child Safety, and that body capture can be left off.

### Removed

- **Parental controls policy template and Family router template:** Child Safety replaces them. Existing `auto/family` routers keep working as ordinary routers, and Security → Categories no longer lists the Family categories (a policy that already selects one keeps it).

### Fixed

- **Recent requests load fast.** The personal dashboard, a person's page, a service token's page and the token request lists no longer count the whole request history to show a few recent requests. The first load on a cold database took 5–9 s and now takes about 0.1 s.
- **Policy rules read X-Forwarded-For only from trusted proxies.** The X-Forwarded-For condition used to match the header as any client sent it, so a caller could forge an address to dodge or trigger a rule. It now reads the chain only when the connection comes from `JANUS_TRUSTED_PROXIES`, as the request log already did; without trusted proxies it never matches.
- **License expiry no longer locks people out.** Past the grace period, sign-in through additional identity providers and LDAP kept by the key stopped. It now keeps working, as the "expiry never disrupts work" rule says; adding a provider waits for a renewed key.
- **Deleting is never paused by the license.** An LDAP directory or an extra sign-in provider can be removed after a license downgrade. Rotating a SCIM token now needs a valid Business license, like creating one.
- **A saved Chat access restriction keeps applying** after the license expires or is downgraded to Community, instead of opening Chat to everyone; administrators can still lift it.
- **Seats are counted at first sign-in.** People added by SCIM, the directory or an administrator now need a free licensed seat at their first sign-in, and turning a disabled account back on (on its profile or through SCIM) needs a free seat too. Administrators are exempt; SCIM provisioning itself never fails on seats.
- **Security policies created through the API keep no matched text unless asked**, as in the editor (the API used to default capture on). Existing policies are unchanged.
- **Content-safety violations are pruned** after 90 days or 100,000 rows. They were never pruned.
- **Upgrading a database first migrated by 1.2.0 works.** 1.2.0 recorded the money widening as migration 0011, which was later renumbered 0013; a 1.2.0 database failed on upgrade with "duplicate column". The old name is now recognised.
- **Load-balanced pools: a server added under Failover is a standby.** It gets the next priority number instead of 0, so it no longer shares traffic with the server already there.
- **Pool retries keep the same checks.** When a pool member fails and Janus retries on the next member, it now only moves to a member the same Security Gateway checks, Child Safety model blocks and quotas allow; a member that would need different checks, is blocked for the caller, or is over the caller's quota is skipped.
- **Classifiers can't answer requests.** A Security Gateway classifier can no longer be an alias's target, fallback or pool member, a model a managed model serves through can't be given a classifier role, and a request that still resolves to one is refused.
- **Quotas for service tokens in the admin UI** (the API already took them), and **team leads can edit a quota's limit and breach behaviour** in place.
- **Team lead quotas follow the license and the team.** Team leads can no longer create quotas while license creation is paused, and can no longer create or change quotas for a deleted team.
- **Deleting a team keeps its keys working.** API keys, Chat conversations and "Working under" selections that used the team switch to personal context, and their owners get a notification.
- **Deleting a team removes its Child Safety assignment.**
- **Revoking a service token** (or moving its expiry into the past) takes effect on every replica immediately.
- **Model discovery:**
  - When an upstream briefly lists no models, for example while a vLLM or llama.cpp server restarts, Janus counts that as a failed check and keeps its enabled models as they are, instead of marking every one of them stale.
  - A model that stops being listed and comes back returns to the state it had (enabled, disabled or awaiting approval), so aliases, pools, routers, grants and Chat defaults that use it keep working without re-approval.
  - Administrators get a notification when enabled models stop being listed by their upstream and are marked stale.
- **Auto-routing:**
  - A router whose default is an alias or a pool follows that alias as it is today: its fallback, a repoint and the pool's other members work exactly as when the alias is called directly. The router stays in the model list and the Chat model picker while the alias can serve.
  - The routing decision model no longer sees a message a Security Gateway policy blocks. With a blocking or redacting policy, or for a child covered by Child Safety, the router decides only after those checks pass.
  - A shadow router decides from the redacted text, the same text the model receives.
  - Routing no longer picks, or stays on, a route whose model (or alias) a child's age range blocks; it uses the next route the child may use or the default. A router whose default is blocked for a child no longer refuses the child before routing.
  - Routing evaluation never replays a conversation of someone covered by Child Safety to the default or the judge model.
  - Chat sends the conversation as the routing session, so turning a tool on or off or saving a memory no longer moves a conversation to another model mid-reply.
- **Classifiers:**
  - Rotating the API key or base URL of an upstream that hosts a Security Gateway, Auto-routing or Child Safety classifier takes effect on every replica within a few seconds. Before, it took effect only after a restart.
  - A classifier whose model is disabled or marked stale in the model catalog is no longer called. Each check's fail setting (open or closed) decides what happens instead.
  - Generative guard classifiers (for example Llama Guard on a paid API) are priced from the model's rate card in usage and cost reports, like decision classifiers.
  - Auto-routing's own decision calls are recorded as Auto-routing cost (client `janus-auto-routing`), not Security Gateway cost.
  - Shadow routing decisions and evaluation guard checks are tied to the request that caused them, so their cost shows against that request.
  - A request's classifier call count and wait include the checks added by the model a router chose.
  - Usage insights classifies what the caller wrote, not the instructions Janus adds for routers or Child Safety.
- **Alerts:**
  - "Security classifier unavailable" is sent once per outage for the whole cluster, instead of every 30 seconds from every replica. A "Security classifier recovered" notice follows when the classifier answers again.
  - "Upstream unreachable" and Child Safety "blocked" notices are sent once by the whole cluster, not once per replica.
  - The `janus_license_expiry_timestamp_seconds` metric updates as soon as a license is installed or removed.
- **Security Gateway:**
  - A Security Gateway block on the decisions API (`/v1/decisions`, `/v1/systemone`) always answers with the 403 error object, even when the policy uses a synthetic refusal; decisions clients could not read a chat-style refusal.
  - Non-streaming replies larger than the response size limit are no longer passed through unchecked when a reply check applies: a child covered by Child Safety gets the stop notice instead, and a reply policy in block or redact mode checks the first part of the reply and withholds it on a match.
  - Security → Violations says "in a page Chat read" for a violation found in a page, search result or file text rather than in what the person wrote.
- **Child Safety:**
  - Pages and search results Chat reads for a child are judged as content shown to the child, not as the child's own message. A flagged page is withheld from the model, and the child is never shown the support message or reported to a parent because of it.
  - A child's sound and video files are always turned into text and checked before a model reads them. If their age range does not allow it, the files are refused when attached.
  - Chat no longer offers children picture, video or music tools that Child Safety would refuse, and says why under Tools & models.
  - Chat no longer picks an image, video, music, speech-to-text or video-watching model that a child's age range blocks.
  - A child can no longer leave the team that keeps Child Safety on for them.
  - Administrators are notified when someone stops being covered by Child Safety because a team was deleted, they were removed from it, or a directory sync changed their teams.
- **Chat:**
  - Chat no longer treats a web page, search results or the text made of an attached sound or video file as something the person wrote. When one contains instructions aimed at the assistant (prompt injection), Chat withholds it from the model, shows "Withheld something it read" in the reply and still answers, instead of blocking the whole reply.
  - The tokens and cost under a reply cover the whole reply: every tool and research round, retries, images, video, music, transcripts and descriptions, and the chat's automatic title. The "this chat" total includes every branch and every Compare answer.
  - A reply's notes and footer no longer show an auto-routing evaluation (judge) request in place of the reply's own.
  - People outside the Chat access restriction can still open a chat someone shared with them, and someone who loses Chat access can still see and revoke the share links they made.
  - In local-only mode, Chat exports no longer show cost.
- **People and retention:**
  - A deleted or disabled person's chat share links stop opening at once.
  - Personal subscription tokens of a deleted or disabled person are no longer renewed in the background.
  - Chats a person deletes are removed for good, with their messages and files, 30 days after the delete.
  - In-app notifications are deleted after 90 days.
  - Security Gateway and Child Safety violations, and Usage insights results, are never kept longer than the request log (`JANUS_USAGE_RETENTION_DAYS`).
- **Proxy and streaming:**
  - Streamed `/v1/responses` calls no longer fail with 400 (`stream_options` is sent to Chat Completions and Completions only).
  - Streamed Claude 4+ replies without an output limit are no longer cut off at 4,096 tokens.
  - Long streamed replies are no longer cut off by the total timeout while they keep streaming; they time out on silence.
  - When Janus fits a request to a model's limits and sends it again, the resend gets the same timeouts as the first try, so long streams and requests with provider-run tools are no longer cut off early.
  - Image, video and speech requests are no longer cut off by the time-to-first-byte limit.
  - Downloading a finished Veo video no longer fails with 401.
  - Video status checks and other requests without a body are routed when they name a personal-plan or renamed model, instead of being refused.
- **Metering:**
  - Speech-to-text is metered by seconds of audio, not upload size.
  - Embeddings and moderation responses without usage no longer count output tokens.
  - Transcription and realtime models are no longer listed as chat models.

### Security

- **Built with Go 1.26.10**, which fixes crypto/x509 trusting the compromised eMudhra intermediate certificates (CVE-2026-111943, GO-2026-6809).
- **golang.org/x/image 0.47.0** fixes three WebP decoder issues reachable from Chat image uploads (GO-2026-6222, GO-2026-5061, GO-2026-4961).
- **KaTeX 0.19.1** for math in Chat replies fixes a prototype-pollution bypass of KaTeX's trust restrictions (GHSA-238p-pmpm-9mq7).

## [2026.10.4] — 2026-10-18

### Added

- **Security categories for content safety** (Security → Categories). Content safety checks now default to a new **Categories** method: a decision model checks the categories a policy selects, and each one counts when the classifier is at least as sure as that category's minimum confidence.
  - Built in: 14 **Safety** categories (the standard hazard categories under plain names) and 5 **Family** categories for parental controls: Homework done for them, Not suitable for children, Getting around parental controls, Sharing personal information, Feeling low or unsafe. Add your own, edit or reset the built-in wording, or follow a Usage insights category instead of writing one.
  - Each category has what it includes and does not include, a minimum confidence and test examples. **Try a request** shows the probability for every category that is on; **Test all examples** runs every example at once.
  - A check can ask about all its categories in one question, or one yes/no question per category; the policy editor shows the resulting classifier calls.
  - The fixed hazard list stays available as **Llama Guard compatible**; existing checks keep it unchanged. A category an enabled policy uses can't be deleted or turned off.
  - Blocking stays a Business feature; observing works on every edition.
- **Parental controls policy template** (Security → Policies). Opens a new policy with content safety on the Family and critical Safety categories (requests and replies), plus secrets and personal data checks, ready to bind to a group or a family router.
- **Violations by category.** Content safety violations show category names, the Violations tab filters by category, and the Security overview lists the top categories of the last seven days.
- **Router instructions** (Auto-routing). A router can add text to the system prompt of the requests it serves: router-wide instructions for every request, plus instructions per route and for the default, up to 8,000 characters each.
  - Added before the caller's own system prompt on chat completions, Anthropic messages and Responses requests, on every turn including sticky ones, after the Security Gateway and the classifier have read the caller's text (instructions are not scanned). They count as input tokens and callers can't see or remove them.
  - Shadow routers apply the router and default instructions; evaluations replay the default with its instructions.
  - The request log shows which instructions were added (router, route, default), and routers that disclose routing send `X-Janus-Route-Instructions`.
- **Family router template** (Auto-routing → New router). Six routes for children: a supportive listener for feeling low or unsafe (with a pointer to a trusted adult and the 988 Lifeline), kind refusals for content not suitable for children and for getting around parental controls, a privacy coach for personal information, a tutor that gives hints instead of answers for homework shortcuts, and normal help for homework learning. Router-wide instructions keep every answer age-appropriate, teach rather than hand over homework, and never repeat personal details a child shares. Sticky is off, so every message is judged; missing Family categories are created with the router.

### Fixed

- **Classifier benchmark:** starting a benchmark could race with the run that had just begun and return a half-written result.

## [2026.10.3] — 2026-10-16

### Added

- **Auto-routing** (Administration → Auto-routing). Let Janus pick the model for each request. A router is a model name callers use (`auto/legal`, `auto/smart`): a decision model classifies each request by kind of work and difficulty, and the router sends it to the first route that fits, or to its default. Routing never fails a request; an unsure, slow or failed classifier, or no fitting route, serves the default.
  - Routes choose a model or managed model by routing category, difficulty band, context fit, grant and quota, and set thinking (as requested, fixed, or scaled with difficulty). Templates: Cost saver, Keep specialist work on-prem, Effort scaler, Coding by difficulty.
  - 15 built-in routing categories plus a Legal example, each with includes/does-not-include descriptions, a minimum confidence and test examples; or follow a Usage insights category.
  - Draft, Shadow (served by the default while Janus records what it would have done) and Live states. Conversations stick to their route (30 minutes by default) without another classifier call, and later turns are held to the same rules as the first.
  - Routers are managed models: grant them, bind security policies and scope quotas to them.
  - Try routing, and a batch test of each category's examples with any classifier; a warning when a hosted classifier would read prompts that are routed to self-hosted models.
  - **Evaluation**: a sample of a route's requests is also answered by the default, out of band, and a judge model compares the two blind, twice with the order swapped. Verdicts, a 95% range and cost against the default per route; prompts and answers are never stored. A daily count, budget, end date and a busy-gateway pause bound it, and it never counts against the caller's quota.
  - The request log shows the router asked for, the model that served and why; optional `X-Janus-Route`, `X-Janus-Route-Reason` and `X-Janus-Route-Model` response headers.
- **Usage insights** (Administration → Usage insights). See what kinds of work people use AI for. A classifier labels sampled chat requests from a built-in taxonomy of 22 categories (Coding, Technical help, Legal, Medical and health, Writing and editing, and so on), plus your own categories and subcategories. Reports show categories over time, share, confidence, subcategories, models and people, the mix per team, and the classifier's own latency, failures, tokens and cost. Only labels are stored, never prompts.
  - Any decision model can classify (System One models such as TypeSafe Jev, Bespoke Nimble or Laya, served by TypeSafe, OpenRouter, Ollama or llama.cpp; or OpenAI Decisions models), or any chat model Janus can reach, prompted to answer in JSON.
  - Runs in the background (no added latency) or inline, where the label is returned in `X-Janus-Category` within a time budget; a classifier failure never fails the request.
- **Decision models.** A new model role for classifiers that answer typed questions (yes/no, choice, score) in the System One format (`/v1/systemone`) or the OpenAI Decisions format (`/v1/decisions`). Janus picks the format from the provider and translates between them.
  - **As security guards**: a decision model can back prompt-injection checks, content-safety checks (requests and, observed, responses), or both, as an alternative to Llama Prompt Guard 2 and Llama Guard 4. Model-backed checks run at the same time, so a request waits for its slowest guard, not all of them in turn. Checks bound to the same decision model are asked together when the model can, or in parallel when it cannot. Two options per check: **What to judge** (the new turn, or the whole conversation) and **Long text** (the last 12,000 characters, or the whole text in windows).
  - **For people and apps**: call any granted decision model at `/v1/decisions` (OpenAI SDKs), `/v1/systemone` (TypeSafe SDK) or `/api/alpha/decisions` (OpenRouter SDK). Calls are granted, checked by security policies (questions and evidence both), counted against quotas, priced and logged like any other request. A decision model that blocks requests in a security policy can't be granted unless an administrator allows it. `/v1/models` lists decision models with `janus.kind: "decision"`.
  - **Pricing per provider**: each decision model has a cost source (automatic, the provider's reported charge, the rate card, or free) and an optional fee per call; the same figure prices Janus's own classifier calls.
- **Classifier benchmark** (Usage insights → Performance). Measure what your classifier choices cost each request: the wait with nothing else running, typical and 95th-percentile wait at rising concurrency, classifier calls per request, and the most simultaneous requests that stay within a latency budget you set. Sample prompts run through the real classifiers; nothing is forwarded or logged.
- The request log records how long each request waited on classifiers and how many calls that took, shows how Usage insights labelled it (Classified as, with a filter), and troubleshooting captures include every classifier call a request caused.
- **Models page**: filter a large catalog by kind, by what a model is used as, by price and by access, with counts on every choice; every column sorts, and unpriced models sort last, never as free. **Requests page**: filter and sort by kind, model, status, time to first byte and classifier wait.

### Changed

- **Thinking settings work on every provider.** Chat clients such as Open WebUI send one reasoning effort, temperature and set of tools to every model, and providers each refused part of that. When a provider refuses a setting and names it, Janus now fits the request and sends it again before anything reaches the caller, and remembers the fix per model for a day: a refused reasoning level becomes the nearest one the model takes, a refused temperature or top_p is left out, and GPT-5/GPT-6 tool calls go through OpenAI's Responses API and come back as a normal chat completion. Changes are shown in `X-Janus-Reasoning-Adjusted` and the request log.
- The navigation item **Tokens** is now **API Tokens**.
- **Helm chart renamed to `janus-helm-chart`** (chart 0.2.0, file `janus-helm-chart-0.2.0.tgz`, source in `charts/janus-helm-chart`). Rendered resource names and labels are unchanged, so `helm upgrade` of an existing release works as before; point it at the new file.
- **Offline container images** are attached to the release as `janus-container-image-2026.10.3-linux-amd64.tar` and `janus-container-image-2026.10.3-linux-arm64.tar`, for installing without registry access (`docker load -i …` or `podman load -i …`).
- Built with Go 1.26.9.

### Fixed

- **Claude now thinks when asked.** `reasoning_effort` was dropped on the way to Anthropic. Claude 4.6 and later (all of Claude 5) get adaptive thinking with that effort and return a summary of the thinking as `reasoning_content`; earlier models get a thinking budget kept within the model's output limit. Auto-routing's forced levels use the same translation.
- Gemini tool calls no longer fail on the second turn when the client drops the thought signature: Janus restores it.
- An observe-mode security check no longer blocks requests when its classifier is down; fail closed applies to blocking checks only.
- A failed decision-model catalog read no longer switches decision models off.
- Classifier benchmarks interrupted by a restart no longer show as running forever, and only one runs at a time across replicas.

## [2026.10.2] — 2026-10-04

### Added

- **Google Gemini** as a provider: choose Google Gemini (AI Studio key) and paste an API key from Google AI Studio. Janus uses Google's OpenAI-compatible endpoint, lists the models the key can call with their context windows (Live-API models, which that endpoint cannot call, are left out), meters thinking tokens as output as Google bills them, and records implicit prompt-cache hits as cached input. The bundled reference prices Gemini 2.5 Flash and Flash-Lite, 3 Flash Preview, 3.1 Flash-Lite, 3.5 Flash and Flash-Lite, and Embedding 2.
- Adding an upstream starts from a provider list: OpenAI, Anthropic, Google Gemini, Google Vertex AI, AWS Bedrock, xAI, Mistral, OpenRouter, Groq, DeepSeek, Together AI, Fireworks AI, Cerebras, Moonshot AI, the self-hosted engines, and any other OpenAI-compatible endpoint. Choosing one fills in its documented base URL and a suggested name. Both stay editable, and a value you typed is kept when you switch provider.

### Fixed

- A base URL that ends in an API version (`…/v1`, `…/openai/v1`, Google's `…/v1beta/openai`) is used as the API root, the way providers document it for OpenAI clients. Before, only a trailing `/v1` was recognised, so `…/v1beta/openai` was called as `…/v1beta/openai/v1/…` and failed.
- Streamed output speed for providers that generate reasoning without streaming it (Gemini) is measured over the whole call; it was divided by the few milliseconds after the first byte and reported thousands of tokens per second.
- On a phone, the Upstreams page no longer scrolls sideways when an upstream has a discovery error.

## [2026.10.1] — 2026-10-04

### Added

- **Load-balanced model pools** (Business). A managed model can put several servers running the same model behind one name. Balancing can be failover, round robin by weight, least loaded (queue length read from each vLLM or llama.cpp server's `/metrics` every 2 seconds) or context aware (share of each server's context capacity in use, from vLLM KV-cache figures or llama.cpp `/slots`). Every turn of a conversation goes to the server that already holds its prompt cache, recognised from a session header, `prompt_cache_key`, or the conversation's opening when the client sends neither. A server that refuses a request before answering is skipped within the same call; repeated failures take it out on every replica together. Responses carry `X-Janus-Pool-Member` and `X-Janus-Pool-Reason`, and the editor shows each server's queue, context use and prompt-cache hit rate live.
- **Personal subscriptions.** People can connect a provider plan they already pay for (OpenAI ChatGPT Plus or Pro, GitHub Copilot, xAI SuperGrok or X Premium+, Mistral) on the new Subscriptions page and call its models as `my/<provider>/<model>` with their own Janus token. Calls are metered, logged and covered by security policies like any other. Administrators turn the feature on organization-wide; it is off in offline mode. Reasoning effort is fitted to what each plan's model accepts, and a sign-in that stops working returns `policy.subscription_reauth_required`.
- **Model speed and activity.** Model cards show tokens per second and jobs per day with a trend; the admin Overview has a Model performance card charting each model's concurrency, speed and input size over time; the live readout adds a per-second line. Engine-measured speeds (including vLLM per-request metrics) are preferred over Janus's own estimates.
- A **Self-hosted engines** guide covering the vLLM, llama.cpp, Ollama and TEI flags that give Janus exact token counts, speeds, context windows and live pool load.
- **Performance mode** (Business, `JANUS_PERFORMANCE_MODE=true`) writes usage in 100 ms batches and commits without waiting for the database's disk flush, for the busiest gateways. A database crash can lose about the last 0.5 s of usage records and a replica killed without a graceful shutdown up to 100 ms of them; graceful shutdowns lose nothing. The state is shown on Admin → System.
- `JANUS_DB_MAX_CONNS` (default 25) caps each replica's PostgreSQL connection pool. The previous fixed ceiling was 50.

### Changed

- **Built for large networks.** Usage is recorded without locking shared rows, which roughly tripled per-replica throughput in testing and lets throughput grow with replicas. Console pages that show 30-day usage per row (API tokens, Service tokens, Managed models, the admin Overview) read hourly totals that a background job keeps current, so they load in well under a second after millions of requests instead of tens of seconds. The figures still match the request log exactly. The first start after upgrading fills the totals from existing history in the background (about 4 seconds per million requests); pages work normally meanwhile.
- **Usage keeps the team it was admitted with.** Joining, leaving or switching teams no longer moves recorded usage, including a person's first team. To move a token's history, use **Change team** on the token and choose to move its recorded usage.
- The Subscriptions page has a tab per provider, lists the models you use first, and adds models from a side panel; removing a model can be undone.
- Managed models open in a side panel, and Model grants is one dense table like the other admin pages.
- The Troubleshooting page covers every error code Janus can return.
- Quota rules are cached for the configuration cache interval and refreshed on every quota change, and `last_used_at` on tokens is written at most every 30 seconds per token.

### Fixed

- A stream the provider ends early is recorded as a failure, and streams without a usage block are estimated from the text they carried instead of being metered as zero.
- Writing a usage record no longer clears the model and rate-card caches.

## [2026.9.5] — 2026-09-26

### Added

- One-paste activation: install the activation code from the license portal and tick **Automatically renew and sync** in the same step. The gateway installs the key, stores the sync token, and reports any sync problem immediately.
- License & updates opens with a single verdict: a green check when the gateway is licensed and healthy, a yellow **Attention needed** listing each reason (expiring without confirmed renewal, grace period, over seats or nodes, renewal sync stale or failing, cancellation scheduled, clock skew, unsupported version), and a red **Not properly licensed** when the key is expired or invalid. The page fits on one screen at common desktop sizes.

### Changed

- Reports: a redesigned result view, library actions, and cleaner PDF, CSV and spreadsheet exports.
- My teams is one compact workspace per team: header, a summary strip (members, requests, tokens, spend, error rate), an activity chart, usage by model and the member roster side by side.
- Admin tables act from one line per row: row actions are icon buttons whose label appears on hover and keyboard focus, and the actions column stays pinned on narrow windows. People uses tighter rows and a Rows per page choice (25–200).
- License sync token and key fields use the standard themed inputs.

### Fixed

- The same model name served by more than one upstream no longer breaks grants: a request goes to the most recently discovered copy the caller is granted and is billed at that copy's rate card. The Models and Grants pages label copies by upstream.
- Input tokens-per-second no longer counts prompt-cache hits as processed input.
- An upstream can be created with the name of a deleted one (deleted upstreams keep usage history but no longer reserve their name).
- The container image no longer declares `VOLUME /data`, so PostgreSQL deployments do not get an anonymous volume. SQLite users still mount `/data` as documented.
- "Rows per page" no longer wraps on narrow tables; Help's topic list and snippet tabs render correctly.

## [2026.9.4] — 2026-09-25

### Fixed

- Local-only mode (`JANUS_LOCAL_ONLY=true`) can enable newly discovered models again. The mode hides all pricing, but enabling a model that had never been priced was still refused with "Save a rate card first", leaving no way to enable it. A rate card is now required only when cost tracking is on, and the Models, Upstreams and Administration pages no longer ask local-only administrators to price models.

## [2026.9.3] — 2026-09-24

### Added

- Linux server installation: `sudo python3 install.py` installs Janus Edge as a systemd service running as an unprivileged `janus` user, with HTTPS on port 443 and port 80 redirecting to HTTPS. The first administrator is created while the gateway still listens only on loopback, so nobody else can claim a new server.
- Certificates: a self-signed certificate is created on first install; `janus-ctl cert install` installs your own certificate after checking that the key matches and it has not expired, and `janus-ctl cert acme` obtains a Let's Encrypt certificate over HTTP-01 and renews it automatically with a systemd timer.
- `janus-ctl status`, `upgrade` and `uninstall` manage the service. Upgrades back up a SQLite database first and never rotate the encryption key; uninstall keeps configuration and data unless `--purge` is given.

### Changed

- The previous no-sudo installation into `~/.local` with the foreground loopback launcher remains available as `python3 install.py --user`.
## [2026.9.2] — 2026-09-21

### Added

- Opt-in automatic license renewal sync for subscription licenses, off by default, under Admin → Settings → License & updates. Enable it explicitly in the UI or with `JANUS_LICENSE_SYNC=true`; storing a sync token or installing an online key never enables it on its own, and offline mode always prevents remote sync.
- Sync token onboarding: paste the raw sync token from the license portal, save, and use Sync now. Blank saves preserve the stored credential, and a clear action removes it. `JANUS_LICENSE_SYNC_TOKEN` pins the credential from the environment.
- Renewal attention notices in the shell banner and the license card that are independent of signed license validity: cancellation, payment failure, stale or failed sync, and exhausted grace stay visible while routine expiry warnings are suppressed only during a fresh, confirmed automatic renewal.

### Changed

- Revocation recovery is replay-safe: after an advisory revocation the gateway keeps syncing but clears the warning only for a newer same-identity signed license accompanied by fresh subscription evidence, so an old revoked response cannot restore a stale state.

## [2026.9.1] — 2026-09-20

### Added

- Initial public release of Janus Edge, a self-hosted AI gateway with provider routing, model discovery, and OpenAI-compatible APIs.
- User and service tokens, identity-provider integration, local authentication, team membership, quotas, and usage reporting.
- Security policies, guard classifiers, audit logging, and administrative troubleshooting.
- Separate personal Team workspaces and organization-wide team management under Administration → People → Teams.
- Offline license verification and self-hosted installation support.
