/**
 * AI subscription tools through the inspecting proxy: plain-word labels for
 * what the proxy records, and the small, pure generators behind the admin
 * "Device setup" files and the person's "Connect a subscription tool" page
 * (certificate install scripts, tool environment lines, Claude Code managed
 * settings). Pure functions so their output is pinned by golden tests.
 */

import { formatNumber } from './format';

export type DeviceOS = 'macos' | 'linux' | 'windows';
/** system = installed for everyone by IT (needs admin rights); user = by the person, for themselves. */
export type InstallScope = 'system' | 'user';
export type ToolId = 'claude' | 'codex' | 'gemini' | 'copilot' | 'cursor' | 'other';

export const OS_OPTIONS: { id: DeviceOS; label: string }[] = [
  { id: 'macos', label: 'macOS' },
  { id: 'windows', label: 'Windows' },
  { id: 'linux', label: 'Linux' },
];

export const TOOL_OPTIONS: { id: ToolId; label: string; command: string }[] = [
  { id: 'claude', label: 'Claude Code', command: 'claude' },
  { id: 'codex', label: 'Codex', command: 'codex' },
  { id: 'gemini', label: 'Gemini CLI', command: 'gemini' },
  { id: 'copilot', label: 'GitHub Copilot CLI', command: 'copilot' },
  { id: 'cursor', label: 'Cursor CLI', command: 'cursor-agent' },
  { id: 'other', label: 'Other tools', command: '' },
];

/** Placeholder shown wherever a person's key goes. */
export const KEY_PLACEHOLDER = 'YOUR_JANUS_KEY';

/* --- Labels ------------------------------------------------------------- */

const PROVIDERS: Record<string, string> = {
  anthropic: 'Anthropic',
  openai: 'OpenAI',
  google: 'Google',
  xai: 'xAI',
  mistral: 'Mistral',
};

export function providerLabel(provider: string): string {
  if (!provider) return 'Other';
  return PROVIDERS[provider] ?? provider;
}

/**
 * The tool the proxy recorded, in words. The proxy records one id per known
 * tool (claude-code, codex, gemini-cli, …) and otherwise the User-Agent's
 * product token as sent; the raw tokens it recorded before are kept so an
 * old row still reads right.
 */
const CLIENT_APPS: Record<string, string> = {
  'claude-code': 'Claude Code',
  'claude-cli': 'Claude Code',
  codex: 'Codex',
  codex_cli_rs: 'Codex',
  codex_exec: 'Codex',
  codex_vscode: 'Codex (VS Code)',
  'gemini-cli': 'Gemini CLI',
  geminicli: 'Gemini CLI',
  grok: 'Grok CLI',
  'qwen-code': 'Qwen Code',
  opencode: 'opencode',
  'mistral-vibe': 'Mistral Vibe',
  bun: 'Bun runtime',
};

export function clientAppLabel(app: string): string {
  if (!app) return 'Not reported';
  return CLIENT_APPS[app.toLowerCase()] ?? app;
}

/** "1 person", "3 people": a count with the noun that agrees with it. */
export function countOf(n: number, one: string, many: string): string {
  return `${formatNumber(n)} ${n === 1 ? one : many}`;
}

const REASONS: Record<string, string> = {
  subscription_tools_blocked: 'Turned off for their group',
  child_safety: 'Child Safety',
  policy_check_unavailable: 'Policy check unavailable',
  request_not_inspectable: 'Request could not be read',
  websocket_refused: 'WebSocket refused, cannot be checked',
  not_inspected: 'WebSocket, not inspected',
  secrets: 'Secrets',
  pii: 'Personal information',
  prompt_injection: 'Prompt injection',
  classifier_unavailable: 'Safety model unavailable',
};

export function reasonLabel(reason: string): string {
  if (!reason) return '—';
  if (REASONS[reason]) return REASONS[reason];
  const warned = reason.startsWith('warned:') ? reason.slice('warned:'.length) : '';
  if (warned) return `Flagged in tool output: ${(REASONS[warned] ?? warned.replace(/_/g, ' ')).toLowerCase()}`;
  const observed = reason.startsWith('observed:') ? reason.slice('observed:'.length) : '';
  if (observed) {
    return `Noted: ${observed
      .split(',')
      .map((r) => (REASONS[r] ?? r.replace(/_/g, ' ')).toLowerCase())
      .join(', ')}`;
  }
  const words = reason.replace(/_/g, ' ');
  return words.charAt(0).toUpperCase() + words.slice(1);
}

export function decisionLabel(decision: string): string {
  switch (decision) {
    case 'allow':
      return 'Allowed';
    case 'block':
      return 'Blocked';
    case 'error':
      return 'Check failed';
    default:
      return 'Not checked';
  }
}

export function decisionTone(decision: string): 'success' | 'danger' | 'warning' | 'neutral' {
  if (decision === 'allow') return 'success';
  if (decision === 'block') return 'danger';
  if (decision === 'error') return 'warning';
  return 'neutral';
}

/* --- Paths ---------------------------------------------------------------- */

export interface CertPaths {
  dir: string;
  /** The Janus certificate alone (for NODE_EXTRA_CA_CERTS, which adds to Node's list). */
  cert: string;
  /** The usual public roots plus the Janus certificate (for tools that replace their list). */
  bundle: string;
}

/** Where the certificate files live. User paths are written for the shell
 *  that reads them ($HOME, or $env:USERPROFILE in PowerShell). */
export function certPaths(os: DeviceOS, scope: InstallScope): CertPaths {
  const at = (dir: string, sep: string) => ({ dir, cert: `${dir}${sep}janus-proxy-ca.pem`, bundle: `${dir}${sep}ca-bundle.pem` });
  if (os === 'windows') return at(scope === 'system' ? 'C:\\ProgramData\\Janus' : '$env:USERPROFILE\\.janus', '\\');
  if (scope === 'user') return at('$HOME/.janus', '/');
  return at(os === 'macos' ? '/Library/Application Support/Janus' : '/etc/janus', '/');
}

/** The Claude Code managed settings file location per OS. */
export const MANAGED_SETTINGS_PATH: Record<DeviceOS, string> = {
  macos: '/Library/Application Support/ClaudeCode/managed-settings.json',
  linux: '/etc/claude-code/managed-settings.json',
  windows: 'C:\\Program Files\\ClaudeCode\\managed-settings.json',
};

/* --- Generators ------------------------------------------------------------ */

/** The HTTPS_PROXY value. The user name is ignored by Janus; the key is the password. */
export function proxyUrl(user: string, key: string, addr: string): string {
  return `http://${user || 'janus'}:${key || KEY_PLACEHOLDER}@${addr}`;
}

export interface ScriptInput {
  /** Where the certificate is downloaded from (…/inspect-proxy/ca.pem). */
  url: string;
  /** Its SHA-256 fingerprint, AB:CD:… — the script refuses any other file. */
  sha256: string;
}

export function scriptFileName(os: DeviceOS, scope: InstallScope): string {
  const base = scope === 'system' ? 'install-janus-certificate' : 'install-janus-certificate-for-me';
  return `${base}-${os}.${os === 'windows' ? 'ps1' : 'sh'}`;
}

/**
 * A script that downloads the certificate, refuses it unless the
 * fingerprint matches, adds it to the operating system's trusted roots and
 * writes the files tools point at (certificate + bundle).
 */
export function certInstallScript(os: DeviceOS, scope: InstallScope, input: ScriptInput): string {
  const p = certPaths(os, scope);
  if (os === 'windows') {
    const store = scope === 'system' ? 'Cert:\\LocalMachine\\Root' : 'Cert:\\CurrentUser\\Root';
    const roots = scope === 'system' ? 'Cert:\\LocalMachine\\Root' : 'Cert:\\LocalMachine\\Root, Cert:\\CurrentUser\\Root';
    return `# Install the Janus proxy certificate ${scope === 'system' ? 'for everyone on this PC. Run PowerShell as Administrator.' : 'for you. Windows asks you to confirm.'}
$ErrorActionPreference = 'Stop'
$Url = '${input.url}'
$Sha256 = '${input.sha256}'
$Dir = "${p.dir}"
New-Item -ItemType Directory -Force -Path $Dir | Out-Null
$Cert = Join-Path $Dir 'janus-proxy-ca.pem'
Invoke-WebRequest -UseBasicParsing -Uri $Url -OutFile $Cert
$x = New-Object System.Security.Cryptography.X509Certificates.X509Certificate2($Cert)
$got = [BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash($x.RawData)) -replace '-', ':'
if ($got -ne $Sha256) { Remove-Item $Cert; throw "Wrong certificate (fingerprint $got). Nothing was installed." }
Import-Certificate -FilePath $Cert -CertStoreLocation ${store} | Out-Null
# A bundle of every trusted root, for tools that read one file (Codex, Python).
$pem = foreach ($c in Get-ChildItem ${roots}) {
  '-----BEGIN CERTIFICATE-----'
  [Convert]::ToBase64String($c.RawData, 'InsertLineBreaks')
  '-----END CERTIFICATE-----'
}
$pem | Set-Content -Encoding ascii (Join-Path $Dir 'ca-bundle.pem')
Write-Host "Installed. Certificate: $Cert"
`;
  }
  const head = `#!/bin/sh
# Install the Janus proxy certificate ${scope === 'system' ? 'for everyone on this computer. Run it with sudo.' : 'for you.'}
set -eu
URL='${input.url}'
SHA256='${input.sha256}'
DIR="${p.dir}"
mkdir -p "$DIR"
curl -fsSL "$URL" -o "$DIR/janus-proxy-ca.pem"
got=$(openssl x509 -noout -fingerprint -sha256 -in "$DIR/janus-proxy-ca.pem" | cut -d= -f2)
if [ "$got" != "$SHA256" ]; then
  rm -f "$DIR/janus-proxy-ca.pem"
  echo "Wrong certificate (fingerprint $got). Nothing was installed." >&2
  exit 1
fi
`;
  let body: string;
  if (os === 'macos') {
    body =
      scope === 'system'
        ? `security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain "$DIR/janus-proxy-ca.pem"
# A bundle of the usual roots plus this one, for tools that read one file (Codex, Python).
cat /etc/ssl/cert.pem "$DIR/janus-proxy-ca.pem" > "$DIR/ca-bundle.pem"
`
        : `security add-trusted-cert -r trustRoot -k "$HOME/Library/Keychains/login.keychain-db" "$DIR/janus-proxy-ca.pem"
# A bundle of the usual roots plus this one, for tools that read one file (Codex, Python).
cat /etc/ssl/cert.pem "$DIR/janus-proxy-ca.pem" > "$DIR/ca-bundle.pem"
`;
  } else if (scope === 'system') {
    body = `if command -v update-ca-certificates >/dev/null 2>&1; then
  cp "$DIR/janus-proxy-ca.pem" /usr/local/share/ca-certificates/janus-proxy-ca.crt
  update-ca-certificates
  ln -sf /etc/ssl/certs/ca-certificates.crt "$DIR/ca-bundle.pem"
elif command -v update-ca-trust >/dev/null 2>&1; then
  cp "$DIR/janus-proxy-ca.pem" /etc/pki/ca-trust/source/anchors/janus-proxy-ca.pem
  update-ca-trust extract
  ln -sf /etc/pki/tls/certs/ca-bundle.crt "$DIR/ca-bundle.pem"
else
  echo "Neither update-ca-certificates nor update-ca-trust was found." >&2
  exit 1
fi
`;
  } else {
    body = `# A bundle of the usual roots plus this one, for tools that read one file (Codex, Python).
for b in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem; do
  if [ -f "$b" ]; then cat "$b" "$DIR/janus-proxy-ca.pem" > "$DIR/ca-bundle.pem"; break; fi
done
`;
  }
  return `${head}${body}echo "Installed. Certificate: $DIR/janus-proxy-ca.pem"
`;
}

/** The host of JANUS_PUBLIC_URL ('' when it cannot be read). */
export function janusHost(publicUrl: string | undefined): string {
  try {
    return publicUrl ? new URL(publicUrl).hostname : '';
  } catch {
    return '';
  }
}

/**
 * The variables a tool needs: the proxy, the certificate in the form the
 * tool reads, and NO_PROXY with Janus's own host. The proxy refuses private
 * addresses, so a tool's built-in checks (hooks) to an internal Janus must
 * not go through it.
 */
export function toolVariables(tool: ToolId, paths: CertPaths, proxy: string, host = ''): [string, string][] {
  const vars: [string, string][] = [['HTTPS_PROXY', proxy]];
  if (host) vars.push(['NO_PROXY', host]);
  if (tool === 'claude' || tool === 'gemini' || tool === 'copilot' || tool === 'cursor')
    vars.push(['NODE_EXTRA_CA_CERTS', paths.cert]);
  if (tool === 'codex') vars.push(['CODEX_CA_CERTIFICATE', paths.bundle]);
  if (tool === 'other') {
    vars.push(['NODE_EXTRA_CA_CERTS', paths.cert], ['SSL_CERT_FILE', paths.bundle], ['REQUESTS_CA_BUNDLE', paths.bundle]);
  }
  return vars;
}

/** Ready-to-paste lines that set a tool's variables for the person. */
export function toolEnvLines(os: DeviceOS, tool: ToolId, paths: CertPaths, proxy: string, host = ''): string {
  const vars = toolVariables(tool, paths, proxy, host);
  const command = TOOL_OPTIONS.find((t) => t.id === tool)?.command ?? '';
  if (os === 'windows') {
    const lines = vars.map(([k, v]) =>
      k === 'NO_PROXY'
        ? // Added to any NO_PROXY already set, not in place of it.
          `[Environment]::SetEnvironmentVariable('NO_PROXY', ((@("${v}", [Environment]::GetEnvironmentVariable('NO_PROXY', 'User')) | Where-Object { $_ }) -join ','), 'User')`
        : `[Environment]::SetEnvironmentVariable('${k}', "${v}", 'User')`,
    );
    lines.push(command ? `# Open a new terminal, then run: ${command}` : '# Open a new terminal, then start your tool.');
    return `${lines.join('\n')}\n`;
  }
  const profile = os === 'macos' ? '~/.zshrc' : '~/.bashrc';
  const lines = [
    `# Add these lines to ${profile}, then open a new terminal.`,
    ...vars.map(([k, v]) => (k === 'NO_PROXY' ? `export NO_PROXY="${v}\${NO_PROXY:+,$NO_PROXY}"` : `export ${k}="${v}"`)),
  ];
  if (command) lines.push(command);
  return `${lines.join('\n')}\n`;
}

/** Claude Code reads the same variables from the env block of ~/.claude/settings.json. */
export function claudeUserSettings(paths: CertPaths, proxy: string, os: DeviceOS, host = ''): string {
  // JSON holds literal paths: expand the shell's home variable into a hint the person replaces.
  const home = os === 'windows' ? 'C:\\Users\\YOU' : os === 'macos' ? '/Users/YOU' : '/home/YOU';
  const cert = paths.cert.replace('$HOME', home).replace('$env:USERPROFILE', home);
  // A settings file cannot add to an existing NO_PROXY: it names Janus only.
  const env: Record<string, string> = host
    ? { HTTPS_PROXY: proxy, NO_PROXY: host, NODE_EXTRA_CA_CERTS: cert }
    : { HTTPS_PROXY: proxy, NODE_EXTRA_CA_CERTS: cert };
  return `${JSON.stringify({ env }, null, 2)}\n`;
}

export interface ManagedSettingsInput {
  /** Where IT installs the certificate on each machine. */
  certPath: string;
  /** Optional: only this Claude organization may sign in. */
  orgUUID?: string;
  /** Sends no telemetry, error reports or update checks. */
  disableNonessentialTraffic?: boolean;
}

/**
 * Claude Code managed-settings.json for the whole organization. It trusts
 * the certificate and can pin the Claude organization. HTTPS_PROXY is NOT
 * here: it carries each person's own key, so it is set per person.
 */
export function managedSettingsJson(input: ManagedSettingsInput): string {
  const env: Record<string, string> = { NODE_EXTRA_CA_CERTS: input.certPath };
  if (input.disableNonessentialTraffic) env.CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC = '1';
  const doc: Record<string, unknown> = { env };
  const org = input.orgUUID?.trim();
  if (org) doc.forceLoginOrgUUID = org;
  return `${JSON.stringify(doc, null, 2)}\n`;
}

export const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** Saves text as a file in the browser. */
export function downloadText(fileName: string, text: string): void {
  const url = URL.createObjectURL(new Blob([text], { type: 'text/plain' }));
  const a = document.createElement('a');
  a.href = url;
  a.download = fileName;
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
}

/* --- Built-in tool checks (prompt and tool hooks) ---------------------------- */

/** The variable each person sets to their own Janus key for built-in checks. */
export const HOOK_KEY_VAR = 'JANUS_API_KEY';

/** Seconds a tool waits for Janus. Janus answers within 25 s (its own limit), so a slow guard model still gets a verdict. */
export const HOOK_TIMEOUT_SECONDS = 30;

/** The hook events Janus judges, in the order a turn sends them. */
export const HOOK_EVENTS = ['UserPromptSubmit', 'PreToolUse', 'PostToolUse'] as const;

/** The tools with built-in checks Janus can answer. */
export type HookToolId = 'claude-code' | 'codex' | 'gemini-cli' | 'cursor' | 'copilot';

export const HOOK_TOOLS: { id: HookToolId; label: string }[] = [
  { id: 'claude-code', label: 'Claude Code' },
  { id: 'codex', label: 'Codex' },
  { id: 'gemini-cli', label: 'Gemini CLI' },
  { id: 'cursor', label: 'Cursor' },
  { id: 'copilot', label: 'GitHub Copilot CLI' },
];

/** Where a tool sends its checks. */
export function hookEndpoint(publicUrl: string, tool: HookToolId): string {
  return `${publicUrl.replace(/\/+$/, '')}/api/v1/hooks/${tool}`;
}

/** How Claude Code reaches Janus: a curl command (any address) or its own web hook (public addresses only). */
export type ClaudeHookTransport = 'command' | 'http';

/** The tools the built-in check generators cover. */
export type CheckTool = 'claude' | 'codex' | 'gemini' | 'cursor' | 'copilot';

export const CHECK_TOOL_OPTIONS: { id: CheckTool; label: string }[] = [
  { id: 'claude', label: 'Claude Code' },
  { id: 'codex', label: 'Codex' },
  { id: 'gemini', label: 'Gemini CLI' },
  { id: 'cursor', label: 'Cursor' },
  { id: 'copilot', label: 'GitHub Copilot CLI' },
];

export const CLAUDE_TRANSPORT_OPTIONS: { id: ClaudeHookTransport; label: string }[] = [
  { id: 'command', label: 'Command (works with any Janus address)' },
  { id: 'http', label: 'HTTP (Janus has a public address only)' },
];

export interface ClaudeHooksInput {
  /** JANUS_PUBLIC_URL. */
  publicUrl: string;
  /** Stop the prompt or tool call when Janus cannot be reached (onFailure "block", or exit 2 for the command). */
  blockIfUnreachable: boolean;
  /**
   * command (default): curl posts the step to Janus; works with any Janus
   * address. http: Claude Code's own web hook, which Claude Code refuses
   * for a host that resolves to a private or link-local address.
   */
  transport?: ClaudeHookTransport;
  /** Only HTTP checks that go to Janus may run (allowedHttpHookUrls; http transport only). */
  limitHookUrls?: boolean;
  /** Only hooks from managed settings run (allowManagedHooksOnly); people cannot add or remove their own. */
  managedOnly?: boolean;
}

/** The command a Claude Code command hook runs (exit 2 stops the step when Janus cannot answer). */
export function claudeHookCommand(input: { publicUrl: string; blockIfUnreachable: boolean }): string {
  const curl = `curl -sSf --max-time ${HOOK_TIMEOUT_SECONDS - 2} -H "Authorization: Bearer $${HOOK_KEY_VAR}" -H "Content-Type: application/json" --data-binary @- ${hookEndpoint(input.publicUrl, 'claude-code')}`;
  return input.blockIfUnreachable
    ? `${curl} || { echo "Janus could not check this step, so it was blocked." >&2; exit 2; }`
    : `${curl} || true`;
}

/**
 * The Claude Code settings that send each prompt, tool call and tool
 * output to Janus. With the command transport (default) curl posts the
 * step and prints Janus's answer; curl must trust Janus's certificate
 * (the operating system's store). With the http transport the key comes
 * from each person's JANUS_API_KEY: Claude Code puts a variable in a
 * header only when both the hook's allowedEnvVars and, if set anywhere,
 * httpHookAllowedEnvVars name it.
 */
export function claudeHooksSettings(input: ClaudeHooksInput): string {
  const http = input.transport === 'http';
  const hook = http
    ? {
        type: 'http',
        url: hookEndpoint(input.publicUrl, 'claude-code'),
        headers: { Authorization: `Bearer $${HOOK_KEY_VAR}` },
        allowedEnvVars: [HOOK_KEY_VAR],
        timeout: HOOK_TIMEOUT_SECONDS,
        onFailure: input.blockIfUnreachable ? 'block' : 'continue',
        statusMessage: 'Checking with Janus',
      }
    : {
        type: 'command',
        command: claudeHookCommand(input),
        timeout: HOOK_TIMEOUT_SECONDS,
        statusMessage: 'Checking with Janus',
      };
  const doc: Record<string, unknown> = {
    hooks: Object.fromEntries(HOOK_EVENTS.map((ev) => [ev, [{ hooks: [hook] }]])),
  };
  if (http) doc.httpHookAllowedEnvVars = [HOOK_KEY_VAR];
  if (http && input.limitHookUrls) doc.allowedHttpHookUrls = [`${input.publicUrl.replace(/\/+$/, '')}/api/v1/hooks/*`];
  if (input.managedOnly) doc.allowManagedHooksOnly = true;
  return `${JSON.stringify(doc, null, 2)}\n`;
}

export interface CodexHooksInput {
  publicUrl: string;
  blockIfUnreachable: boolean;
}

/**
 * The command a Codex hook runs: Codex has no web hooks, so curl sends the
 * hook's input to Janus and prints Janus's answer. When Janus cannot be
 * reached (or refuses the key), exit code 2 stops the step; with
 * blockIfUnreachable off the step goes ahead.
 */
/** curl that posts a hook's input (stdin) to Janus and prints Janus's answer. */
function hookCurl(publicUrl: string, tool: HookToolId, event?: string): string {
  const url = hookEndpoint(publicUrl, tool);
  const target = event ? `"${url}?event=${event}"` : url;
  return `curl -sSf --max-time ${HOOK_TIMEOUT_SECONDS - 2} -X POST -H "Authorization: Bearer $${HOOK_KEY_VAR}" -H "Content-Type: application/json" --data-binary @- ${target}`;
}

/** The message a stopped step shows when Janus cannot be reached. */
const UNREACHABLE = `Janus could not check this step (is ${HOOK_KEY_VAR} set?), so it was stopped.`;

export function codexHookCommand(input: CodexHooksInput): string {
  const curl = hookCurl(input.publicUrl, 'codex');
  return input.blockIfUnreachable ? `${curl} || { echo "${UNREACHABLE}" >&2; exit 2; }` : `${curl} || true`;
}

function codexHandler(input: CodexHooksInput) {
  return {
    type: 'command',
    command: codexHookCommand(input),
    timeout: HOOK_TIMEOUT_SECONDS,
    statusMessage: 'Checking with Janus',
  };
}

/** hooks.json for Codex (~/.codex/hooks.json for one person, /etc/codex/hooks.json for a computer). */
export function codexHooksJson(input: CodexHooksInput): string {
  const doc = {
    description: 'Janus built-in checks: every prompt, tool call and tool output is checked by Janus.',
    hooks: Object.fromEntries(HOOK_EVENTS.map((ev) => [ev, [{ hooks: [codexHandler(input)] }]])),
  };
  return `${JSON.stringify(doc, null, 2)}\n`;
}

/** TOML literal string ('…'), or a basic string when the text holds a quote. */
function tomlString(s: string): string {
  return s.includes("'") ? JSON.stringify(s) : `'${s}'`;
}

/**
 * The managed version for Codex: /etc/codex/requirements.toml. Managed
 * hooks are trusted by policy (people do not review them) and stay on even
 * if someone turns hooks off; allow_managed_hooks_only drops everyone's
 * own hooks. managed_dir must be an existing absolute directory.
 */
export function codexRequirementsToml(input: CodexHooksInput & { managedOnly?: boolean }): string {
  const h = codexHandler(input);
  const lines: string[] = ['# Janus built-in checks for Codex. Put this in /etc/codex/requirements.toml.'];
  if (input.managedOnly) lines.push('allow_managed_hooks_only = true');
  lines.push('', '[features]', 'hooks = true', '', '[hooks]', 'managed_dir = "/etc/codex"');
  for (const ev of HOOK_EVENTS) {
    lines.push(
      '',
      `[[hooks.${ev}]]`,
      '',
      `[[hooks.${ev}.hooks]]`,
      `type = "${h.type}"`,
      `command = ${tomlString(h.command)}`,
      `timeout = ${h.timeout}`,
      `statusMessage = "${h.statusMessage}"`,
    );
  }
  return `${lines.join('\n')}\n`;
}

/* --- Gemini CLI, Cursor, GitHub Copilot CLI --------------------------------- */

/** The input every command-hook generator takes. */
export interface HookCommandInput {
  publicUrl: string;
  blockIfUnreachable: boolean;
}

/** Gemini CLI events Janus judges: the prompt, a tool call, a tool's output. */
export const GEMINI_HOOK_EVENTS = ['BeforeAgent', 'BeforeTool', 'AfterTool'] as const;

/** Where Gemini CLI reads settings for everyone on a computer (system settings override the person's). */
export const GEMINI_SYSTEM_SETTINGS_PATH: Record<DeviceOS, string> = {
  macos: '/Library/Application Support/GeminiCli/settings.json',
  linux: '/etc/gemini-cli/settings.json',
  windows: 'C:\\ProgramData\\gemini-cli\\settings.json',
};

/**
 * The command a Gemini CLI hook runs. Exit 2 stops the step with the
 * message (prompt dropped, tool refused, output withheld); any other exit
 * is a warning and the step goes ahead (checked with Gemini CLI 0.70.0).
 */
export function geminiHookCommand(input: HookCommandInput): string {
  const curl = hookCurl(input.publicUrl, 'gemini-cli');
  return input.blockIfUnreachable ? `${curl} || { echo "${UNREACHABLE}" >&2; exit 2; }` : `${curl} || exit 1`;
}

/** The hooks block of Gemini CLI's settings.json (timeout in milliseconds). */
export function geminiSettingsJson(input: HookCommandInput): string {
  const hook = {
    type: 'command',
    name: 'janus',
    command: geminiHookCommand(input),
    timeout: HOOK_TIMEOUT_SECONDS * 1000,
    description: 'Janus built-in checks',
  };
  const doc = {
    hooks: Object.fromEntries(
      GEMINI_HOOK_EVENTS.map((ev) => [ev, [{ matcher: ev === 'BeforeAgent' ? '' : '*', hooks: [hook] }]]),
    ),
  };
  return `${JSON.stringify(doc, null, 2)}\n`;
}

/**
 * Cursor events Janus judges: the prompt, shell commands, MCP calls, file
 * reads (the content before the model sees it), tool output and file
 * edits (recorded; an edit is already made).
 */
export const CURSOR_HOOK_EVENTS = [
  'beforeSubmitPrompt',
  'beforeShellExecution',
  'beforeMCPExecution',
  'beforeReadFile',
  'postToolUse',
  'afterFileEdit',
] as const;

/** Cursor's enterprise (device management) hooks.json per OS. */
export const CURSOR_HOOKS_PATH: Record<DeviceOS, string> = {
  macos: '/Library/Application Support/Cursor/hooks.json',
  linux: '/etc/cursor/hooks.json',
  windows: 'C:\\ProgramData\\Cursor\\hooks.json',
};

/**
 * The command a Cursor hook runs. Exit 2 denies the step; any other exit
 * lets it through unless the hook is failClosed (from cursor.com/docs/hooks;
 * not checked against a running Cursor).
 */
export function cursorHookCommand(input: HookCommandInput): string {
  const curl = hookCurl(input.publicUrl, 'cursor');
  return input.blockIfUnreachable ? `${curl} || { echo "${UNREACHABLE}" >&2; exit 2; }` : `${curl} || exit 1`;
}

/** hooks.json for Cursor (the editor and cursor-agent). */
export function cursorHooksJson(input: HookCommandInput): string {
  const hook: Record<string, unknown> = { command: cursorHookCommand(input), timeout: HOOK_TIMEOUT_SECONDS };
  if (input.blockIfUnreachable) hook.failClosed = true;
  const doc = { version: 1, hooks: Object.fromEntries(CURSOR_HOOK_EVENTS.map((ev) => [ev, [hook]])) };
  return `${JSON.stringify(doc, null, 2)}\n`;
}

/** GitHub Copilot CLI events Janus judges. */
export const COPILOT_HOOK_EVENTS = ['userPromptSubmitted', 'preToolUse', 'postToolUse'] as const;

/** Copilot CLI's machine-wide policy hooks (owned by root, not writable by others). */
export const COPILOT_POLICY_PATH: Record<DeviceOS, string> = {
  macos: '/etc/github-copilot/policy.d/janus.json',
  linux: '/etc/github-copilot/policy.d/janus.json',
  windows: 'C:\\ProgramData\\GitHub\\Copilot\\policy.d\\janus.json',
};

/**
 * The command a Copilot CLI hook runs. Copilot's inputs do not name their
 * event, so the URL does. When Janus cannot answer: a prompt gets a block
 * answer, a tool call exits non-zero (Copilot denies it), a tool output is
 * replaced; open lets each step through (checked with Copilot CLI 1.0.114).
 */
export function copilotHookCommand(input: HookCommandInput, event: (typeof COPILOT_HOOK_EVENTS)[number]): string {
  const curl = hookCurl(input.publicUrl, 'copilot', event);
  if (!input.blockIfUnreachable) return `${curl} || true`;
  switch (event) {
    case 'userPromptSubmitted':
      return `${curl} || echo '${JSON.stringify({ decision: 'block', reason: UNREACHABLE })}'`;
    case 'postToolUse':
      return `${curl} || echo '${JSON.stringify({
        modifiedResult: {
          resultType: 'success',
          textResultForLlm: 'Withheld by Janus: this tool output could not be checked, so it was not passed on.',
        },
      })}'`;
    default:
      return `${curl} || { echo "${UNREACHABLE}" >&2; exit 2; }`;
  }
}

/** A Copilot CLI hooks file (~/.copilot/hooks/janus.json or a policy file). */
export function copilotHooksJson(input: HookCommandInput): string {
  const doc = {
    version: 1,
    hooks: Object.fromEntries(
      COPILOT_HOOK_EVENTS.map((ev) => [
        ev,
        [{ type: 'command', bash: copilotHookCommand(input, ev), timeoutSec: HOOK_TIMEOUT_SECONDS }],
      ]),
    ),
  };
  return `${JSON.stringify(doc, null, 2)}\n`;
}

/** The line that gives a person's tools their key, per OS. */
export function hookKeyLine(os: DeviceOS, key: string): string {
  const value = key || KEY_PLACEHOLDER;
  if (os === 'windows') return `[Environment]::SetEnvironmentVariable('${HOOK_KEY_VAR}', "${value}", 'User')\n`;
  const profile = os === 'macos' ? '~/.zshrc' : '~/.bashrc';
  return `# Add this line to ${profile}, then open a new terminal.\nexport ${HOOK_KEY_VAR}="${value}"\n`;
}

const HOOK_EVENT_LABELS: Record<string, string> = {
  UserPromptSubmit: 'Prompt',
  PreToolUse: 'Before a tool runs',
  PostToolUse: 'Tool output',
  BeforeAgent: 'Prompt',
  BeforeTool: 'Before a tool runs',
  AfterTool: 'Tool output',
  beforeSubmitPrompt: 'Prompt',
  beforeShellExecution: 'Before a tool runs',
  beforeMCPExecution: 'Before a tool runs',
  beforeReadFile: 'File read',
  postToolUse: 'Tool output',
  afterFileEdit: 'File written',
  userPromptSubmitted: 'Prompt',
  preToolUse: 'Before a tool runs',
};

/** A hook event in plain words, with the tool call it checked. */
export function hookStepLabel(event: string, toolName: string): string {
  const label = HOOK_EVENT_LABELS[event] ?? event;
  return toolName ? `${label}: ${toolName}` : label;
}

export function hookToolLabel(tool: string): string {
  return HOOK_TOOLS.find((t) => t.id === tool)?.label ?? tool;
}
