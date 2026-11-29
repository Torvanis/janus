/**
 * Connect a subscription tool: set up Claude Code, Codex, Gemini CLI or a
 * similar tool, signed in with the person's own vendor plan, to go through
 * the Janus inspecting proxy. Three steps (certificate, Janus key, tool
 * settings) and a check that shows the person's own last calls. Shown only
 * while the proxy is on; a person whose group blocks these tools, or whom
 * Child Safety covers, is told so and pointed to Janus Chat or a Janus key.
 *
 * When the organization uses built-in tool checks (Claude Code and Codex
 * asking Janus before each prompt and tool step), a further section says
 * how to give those tools the person's key (JANUS_API_KEY); it shows even
 * when the proxy is off.
 *
 * An existing key's secret is never shown (Janus does not keep it): the
 * lines carry a placeholder unless the person creates a key right here.
 */
import { useState, type ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { api } from '../lib/api';
import { useMe } from '../app/session';
import { AsyncSection, Badge, CodeBlock, EmptyState } from '../components/ui';
import {
  CertificateFacts,
  CertInstallScripts,
  Choice,
  HookEventsTable,
  ProxyEventsTable,
  guessOS,
} from '../components/SubscriptionToolsParts';
import {
  KEY_PLACEHOLDER,
  OS_OPTIONS,
  TOOL_OPTIONS,
  HOOK_KEY_VAR,
  CHECK_TOOL_OPTIONS,
  CLAUDE_TRANSPORT_OPTIONS,
  certPaths,
  claudeHooksSettings,
  claudeUserSettings,
  codexHooksJson,
  copilotHooksJson,
  cursorHooksJson,
  geminiSettingsJson,
  hookKeyLine,
  janusHost,
  proxyUrl,
  toolEnvLines,
  type CheckTool,
  type ClaudeHookTransport,
  type DeviceOS,
  type InstallScope,
  type ToolId,
} from '../lib/subscriptionTools';
import type { MyInspectProxy, MyToolChecks } from '../lib/types';
import { CreateTokenModal } from './Tokens';

export const CONNECT_QUERY_KEY = ['me', 'inspect-proxy'] as const;
export const CHECKS_QUERY_KEY = ['me', 'tool-checks'] as const;

function Step({ n, title, children }: { n: number; title: string; children: ReactNode }): ReactNode {
  return (
    <section className="card stack" aria-labelledby={`connect-step-${n}`}>
      <h2 id={`connect-step-${n}`} className="connect-step-title">
        <span className="connect-step-number" aria-hidden="true">
          {n}
        </span>
        {title}
      </h2>
      {children}
    </section>
  );
}

export function ConnectToolPage(): ReactNode {
  const info = useQuery({ queryKey: CONNECT_QUERY_KEY, queryFn: () => api.get<MyInspectProxy>('/api/v1/me/inspect-proxy') });
  const checks = useQuery({ queryKey: CHECKS_QUERY_KEY, queryFn: () => api.get<MyToolChecks>('/api/v1/me/tool-checks') });
  return (
    <div className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Connect a subscription tool</h1>
          <p className="page-subtitle">
            Use Claude Code, Codex, Gemini CLI and similar tools with your own Claude, ChatGPT or Google plan, through Janus. You
            keep signing in to the tool as usual; Janus checks each request against your organization’s rules on the way.
          </p>
        </div>
      </header>
      <AsyncSection query={info}>
        {(d) => (
          <div className="stack" style={{ gap: 'var(--janus-space-4)' }}>
            <ConnectBody info={d} checksInUse={checks.data?.in_use === true} refetch={() => void info.refetch()} />
            {checks.data?.in_use && (!d.access || d.access === 'allowed') ? (
              <BuiltInChecks checks={checks.data} refetch={() => void checks.refetch()} />
            ) : null}
          </div>
        )}
      </AsyncSection>
    </div>
  );
}

function UseInstead(): ReactNode {
  const me = useMe();
  return (
    <div className="row wrap">
      {me?.chat_available ? (
        <Link className="btn btn-primary" to="/chat">
          Open Janus Chat
        </Link>
      ) : null}
      <Link className="btn" to="/docs/getting-started">
        Use a tool with a Janus key
      </Link>
    </div>
  );
}

function ConnectBody({
  info,
  checksInUse,
  refetch,
}: {
  info: MyInspectProxy;
  checksInUse: boolean;
  refetch: () => void;
}): ReactNode {
  if (!info.enabled) {
    // Built-in checks need no proxy: their section follows on its own.
    if (checksInUse) return null;
    return (
      <section className="card">
        <EmptyState
          title="Not available here"
          body="Your organization has not set up Janus for subscription tools. You can still use Janus Chat, or point your tool at Janus with a Janus key."
          action={<UseInstead />}
        />
      </section>
    );
  }
  if (info.access && info.access !== 'allowed') {
    return (
      <section className="card stack" role="status">
        <div className="row wrap">
          <Badge tone="danger">Turned off for you</Badge>
        </div>
        <p style={{ margin: 0 }}>
          {info.access === 'child_safety'
            ? 'Child Safety applies to your account, so tools signed in with your own plan are turned off. Use Janus Chat, where Child Safety looks after every message.'
            : 'Your administrator has turned off tools signed in with your own plan for your group. Requests from them are refused.'}
        </p>
        <p className="small muted" style={{ margin: 0 }}>
          You can use Janus Chat, or set up your tool with a Janus key instead, where your organization’s models and rules apply.
        </p>
        <UseInstead />
      </section>
    );
  }
  return <ConnectSteps info={info} refetch={refetch} />;
}

function ConnectSteps({ info, refetch }: { info: MyInspectProxy; refetch: () => void }): ReactNode {
  const [os, setOS] = useState<DeviceOS>(guessOS);
  const [scope, setScope] = useState<InstallScope>('user');
  const [tool, setTool] = useState<ToolId>('claude');
  const [creating, setCreating] = useState(false);
  const [created, setCreated] = useState<{ description: string; value: string } | null>(null);
  const paths = certPaths(os, scope);
  const proxy = proxyUrl(info.proxy_user ?? 'janus', created?.value ?? KEY_PLACEHOLDER, info.public_addr ?? '');
  const host = janusHost(info.public_url) || window.location.hostname;
  const lines = toolEnvLines(os, tool, paths, proxy, host);
  const recent = info.recent ?? [];
  const toolName = TOOL_OPTIONS.find((t) => t.id === tool)?.label ?? 'your tool';

  return (
    <div className="stack" style={{ gap: 'var(--janus-space-4)' }}>
      <Step n={1} title="Install the company certificate">
        <p className="small" style={{ margin: 0 }}>
          Your tool must trust Janus’s certificate so Janus can check its requests. Check the fingerprint matches before you
          install it.
        </p>
        <Choice
          label="Who installs the certificate"
          value={scope}
          options={[
            { id: 'user', label: 'I install it' },
            { id: 'system', label: 'My IT team installed it' },
          ]}
          onChange={setScope}
        />
        {info.ca ? (
          <CertificateFacts ca={info.ca} />
        ) : (
          <p className="small">The certificate is not available. Ask your administrator.</p>
        )}
        {scope === 'user' && info.ca ? (
          <CertInstallScripts ca={info.ca} scope="user" os={os} onOSChange={setOS} />
        ) : (
          <>
            <Choice label="Operating system" value={os} options={OS_OPTIONS} onChange={setOS} />
            <p className="small muted" style={{ margin: 0 }}>
              Nothing to do here. The certificate is at <span className="mono">{paths.cert}</span>.
            </p>
          </>
        )}
      </Step>

      <Step n={2} title="Your Janus key">
        <p className="small" style={{ margin: 0 }}>
          Janus knows it’s you by your Janus key, given as the proxy password. Create a key for this tool: Janus shows it once and
          fills it into the lines below.
        </p>
        {created ? (
          <div className="banner banner-warning" role="status">
            <span className="small">
              Key “{created.description}” is filled in below. Copy the lines now: Janus will not show this key again.
            </span>
          </div>
        ) : (
          <p className="small muted" style={{ margin: 0 }}>
            Already have a key? Use it in place of {KEY_PLACEHOLDER}. Janus never shows an existing key again; you can see your
            keys on <Link to="/tokens">API Tokens</Link>.
          </p>
        )}
        <div>
          <button type="button" className="btn btn-primary btn-sm" onClick={() => setCreating(true)}>
            {created ? 'Create another key' : 'Create a key'}
          </button>
        </div>
      </Step>

      <Step n={3} title="Set up your tool">
        <Choice label="Tool" value={tool} options={TOOL_OPTIONS} onChange={setTool} />
        <Choice label="Operating system for the tool settings" value={os} options={OS_OPTIONS} onChange={setOS} />
        <p className="small" style={{ margin: 0 }}>
          {tool === 'other'
            ? 'Most tools read HTTPS_PROXY. Node tools also need NODE_EXTRA_CA_CERTS; Python tools need SSL_CERT_FILE or REQUESTS_CA_BUNDLE.'
            : `${toolName} reads these settings when it starts. Sign in to it with your own plan as usual.`}
        </p>
        <CodeBlock code={lines} language={os === 'windows' ? 'PowerShell' : 'Shell'} />
        {tool === 'claude' ? (
          <details>
            <summary className="small">Or put them in Claude Code’s own settings file</summary>
            <p className="small muted">
              Add this to{' '}
              <span className="mono">
                {os === 'windows' ? '%USERPROFILE%\\.claude\\settings.json' : '~/.claude/settings.json'}
              </span>{' '}
              (replace YOU with your user name):
            </p>
            <CodeBlock code={claudeUserSettings(paths, proxy, os, host)} language="settings.json" />
          </details>
        ) : null}
        {created ? (
          <div className="banner banner-warning" role="note">
            <span className="small">These lines contain your key. Keep them to yourself.</span>
          </div>
        ) : (
          <p className="small muted" style={{ margin: 0 }}>
            Replace {KEY_PLACEHOLDER} with your Janus key, or create one in step 2 to have it filled in.
          </p>
        )}
      </Step>

      <Step n={4} title="Check that it works">
        <p className="small" style={{ margin: 0 }}>
          Ask your tool something, then refresh. Your calls through Janus appear here.
        </p>
        <div>
          <button type="button" className="btn btn-sm" onClick={refetch}>
            Refresh
          </button>
        </div>
        {recent.length === 0 ? (
          <p className="small muted" style={{ margin: 0 }}>
            No calls yet. If your tool fails with a certificate error, step 1 is not finished; if it says the proxy refused it,
            check the key in step 3.
          </p>
        ) : (
          <div className="card card-flush">
            <ProxyEventsTable events={recent} />
          </div>
        )}
      </Step>

      <CreateTokenModal
        open={creating}
        onClose={() => setCreating(false)}
        onCreated={(token, value) => {
          setCreating(false);
          setCreated({ description: token.description, value });
        }}
      />
    </div>
  );
}

/** Built-in checks: coding tools ask Janus before each prompt and tool step, with the person's key. */
function BuiltInChecks({ checks, refetch }: { checks: MyToolChecks; refetch: () => void }): ReactNode {
  const [os, setOS] = useState<DeviceOS>(guessOS);
  const [tool, setTool] = useState<CheckTool>('claude');
  const [transport, setTransport] = useState<ClaudeHookTransport>('command');
  const [creating, setCreating] = useState(false);
  const [created, setCreated] = useState<{ description: string; value: string } | null>(null);
  const recent = checks.recent ?? [];
  const input = { publicUrl: checks.public_url, blockIfUnreachable: true };
  const own: Record<CheckTool, { code: string; file: string; where: string }> = {
    claude: {
      code: claudeHooksSettings({ ...input, transport }),
      file: 'settings.json',
      where:
        transport === 'command'
          ? 'Add this to ~/.claude/settings.json (merge it with what is already there). Claude Code runs curl, on macOS and Linux; curl must trust Janus’s certificate.'
          : 'Add this to ~/.claude/settings.json (merge it with what is already there). Claude Code refuses this for a Janus address on a private network: use Command then.',
    },
    codex: {
      code: codexHooksJson(input),
      file: 'hooks.json',
      where:
        'Save this as ~/.codex/hooks.json, then open /hooks in Codex once to review and trust the checks. Codex runs them with curl, on macOS and Linux.',
    },
    gemini: {
      code: geminiSettingsJson(input),
      file: 'settings.json',
      where:
        'Add this to ~/.gemini/settings.json (merge it with what is already there). Gemini CLI runs curl, on macOS and Linux.',
    },
    cursor: {
      code: cursorHooksJson(input),
      file: 'hooks.json',
      where: 'Save this as ~/.cursor/hooks.json. Cursor (the editor and cursor-agent) runs curl, on macOS and Linux.',
    },
    copilot: {
      code: copilotHooksJson(input),
      file: 'janus.json',
      where: 'Save this as ~/.copilot/hooks/janus.json. Copilot CLI runs curl, on macOS and Linux.',
    },
  };
  const mine = own[tool];
  return (
    <section className="card stack" aria-labelledby="connect-checks-title">
      <h2 id="connect-checks-title" style={{ margin: 0 }}>
        Built-in checks in your coding tools
      </h2>
      <p className="small" style={{ margin: 0 }}>
        Your organization has coding tools (Claude Code, Codex, Gemini CLI, Cursor, GitHub Copilot CLI) ask Janus before each
        prompt is sent and before and after each tool step. The tool needs your Janus key in {HOOK_KEY_VAR}; without it, Janus
        cannot tell who is asking and your tool may stop each step.
      </p>
      <Choice label="Operating system for the key line" value={os} options={OS_OPTIONS} onChange={setOS} />
      <CodeBlock code={hookKeyLine(os, created?.value ?? '')} language={os === 'windows' ? 'PowerShell' : 'Shell'} />
      {created ? (
        <div className="banner banner-warning" role="status">
          <span className="small">
            Key “{created.description}” is filled in above. Copy the line now: Janus will not show this key again.
          </span>
        </div>
      ) : (
        <p className="small muted" style={{ margin: 0 }}>
          Replace {KEY_PLACEHOLDER} with your Janus key (the same key works for the proxy), or create one here.
        </p>
      )}
      <div>
        <button type="button" className="btn btn-sm" onClick={() => setCreating(true)}>
          {created ? 'Create another key' : 'Create a key'}
        </button>
      </div>
      <details>
        <summary className="small">Your IT team did not set the checks up? Add them yourself</summary>
        <div className="stack" style={{ gap: 'var(--janus-space-2)', marginTop: 'var(--janus-space-2)' }}>
          <Choice label="Tool for the checks" value={tool} options={CHECK_TOOL_OPTIONS} onChange={setTool} />
          {tool === 'claude' ? (
            <Choice
              label="How Claude Code reaches Janus"
              value={transport}
              options={CLAUDE_TRANSPORT_OPTIONS}
              onChange={setTransport}
            />
          ) : null}
          <p className="small muted" style={{ margin: 0 }}>
            {mine.where}
          </p>
          <CodeBlock code={mine.code} language={mine.file} />
        </div>
      </details>
      <div className="row-between">
        <h3 style={{ margin: 0 }}>Your last checks</h3>
        <button type="button" className="btn btn-sm" onClick={refetch}>
          Refresh
        </button>
      </div>
      {recent.length === 0 ? (
        <p className="small muted" style={{ margin: 0 }}>
          No checks from your tools yet. Open a new terminal after setting {HOOK_KEY_VAR}, ask your tool something, then refresh.
        </p>
      ) : (
        <div className="card card-flush">
          <HookEventsTable events={recent} />
        </div>
      )}
      <CreateTokenModal
        open={creating}
        onClose={() => setCreating(false)}
        onCreated={(token, value) => {
          setCreating(false);
          setCreated({ description: token.description, value });
        }}
      />
    </section>
  );
}
