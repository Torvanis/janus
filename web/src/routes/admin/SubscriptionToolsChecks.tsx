/**
 * Device setup → Built-in checks: the Claude Code, Codex, Gemini CLI,
 * Cursor and GitHub Copilot CLI settings that
 * make each tool ask Janus before a prompt is sent, before a tool runs and
 * after it ran. They work with or without the inspecting proxy; each
 * person's tool sends their own Janus key from JANUS_API_KEY.
 */
import { useState, type ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { AsyncSection, CodeBlock } from '../../components/ui';
import { Choice, guessOS } from '../../components/SubscriptionToolsParts';
import {
  COPILOT_POLICY_PATH,
  CURSOR_HOOKS_PATH,
  GEMINI_SYSTEM_SETTINGS_PATH,
  HOOK_KEY_VAR,
  MANAGED_SETTINGS_PATH,
  OS_OPTIONS,
  claudeHooksSettings,
  codexHooksJson,
  codexRequirementsToml,
  copilotHooksJson,
  cursorHooksJson,
  downloadText,
  geminiSettingsJson,
  hookKeyLine,
  CHECK_TOOL_OPTIONS,
  CLAUDE_TRANSPORT_OPTIONS,
  type CheckTool,
  type ClaudeHookTransport,
  type DeviceOS,
} from '../../lib/subscriptionTools';
import type { ToolHooksStatus } from '../../lib/types';

const DOCS_CHECKS = '/docs/admin/subscription-tools#built-in-tool-checks';

export function useToolHooksStatus() {
  return useQuery({
    queryKey: ['admin', 'tool-hooks', 'status'],
    queryFn: () => api.get<ToolHooksStatus>('/api/v1/admin/tool-hooks/status'),
  });
}

type CodexPlace = 'managed' | 'file';

function Toggle({
  checked,
  onChange,
  children,
}: {
  checked: boolean;
  onChange: (next: boolean) => void;
  children: ReactNode;
}): ReactNode {
  return (
    <label className="row small" style={{ alignItems: 'flex-start' }}>
      <input type="checkbox" checked={checked} onChange={(e) => onChange(e.target.checked)} />
      <span>{children}</span>
    </label>
  );
}

export function BuiltInChecksSetup(): ReactNode {
  const status = useToolHooksStatus();
  return <AsyncSection query={status}>{(s) => <ChecksGenerators status={s} />}</AsyncSection>;
}

function ChecksGenerators({ status }: { status: ToolHooksStatus }): ReactNode {
  const [tool, setTool] = useState<CheckTool>('claude');
  const [blockIfUnreachable, setBlock] = useState(true);
  const [limitUrls, setLimitUrls] = useState(true);
  const [managedOnly, setManagedOnly] = useState(false);
  const [codexPlace, setCodexPlace] = useState<CodexPlace>('managed');
  const [transport, setTransport] = useState<ClaudeHookTransport>('command');
  const [os, setOS] = useState<DeviceOS>(guessOS);
  const publicUrl = status.public_url;
  const claude = claudeHooksSettings({ publicUrl, blockIfUnreachable, transport, limitHookUrls: limitUrls, managedOnly });
  const codex =
    codexPlace === 'managed'
      ? codexRequirementsToml({ publicUrl, blockIfUnreachable, managedOnly })
      : codexHooksJson({ publicUrl, blockIfUnreachable });
  const codexFile = codexPlace === 'managed' ? 'requirements.toml' : 'hooks.json';
  return (
    <section className="card stack" aria-labelledby="st-checks-setup-title">
      <h2 id="st-checks-setup-title" style={{ margin: 0 }}>
        Built-in checks in coding tools
      </h2>
      <p className="small" style={{ margin: 0 }}>
        These settings make the tool ask Janus before each prompt is sent, before each tool runs (a shell command, a file write, a
        web fetch, an MCP tool), and after it ran. Janus answers with the same rules as the proxy: blocked groups, Child Safety
        and your security policies. They work with or without the proxy.{' '}
        <Link to={DOCS_CHECKS}>What Janus sees and what it can block</Link>
      </p>
      <Choice label="Tool" value={tool} options={CHECK_TOOL_OPTIONS} onChange={setTool} />
      <Toggle checked={blockIfUnreachable} onChange={setBlock}>
        Block if Janus is unreachable. Unchecked, a prompt or tool step goes ahead when Janus does not answer (or refuses the
        key).
      </Toggle>
      {tool === 'claude' ? (
        <>
          <Choice
            label="How Claude Code reaches Janus"
            value={transport}
            options={CLAUDE_TRANSPORT_OPTIONS}
            onChange={setTransport}
          />
          <p className="small muted" style={{ margin: 0 }}>
            {transport === 'command'
              ? 'Claude Code runs curl, which reaches Janus at any address. curl must trust Janus’s certificate (the operating system’s store), and runs on macOS and Linux.'
              : 'Claude Code calls Janus itself. It refuses a Janus address that resolves to a private network address, so use this only when Janus has a public address.'}
          </p>
          {transport === 'http' ? (
            <Toggle checked={limitUrls} onChange={setLimitUrls}>
              Only allow web checks that go to Janus (allowedHttpHookUrls). Other web hooks people add are skipped.
            </Toggle>
          ) : null}
          <Toggle checked={managedOnly} onChange={setManagedOnly}>
            Run only the checks your organization deploys (allowManagedHooksOnly). People cannot add their own hooks, or remove
            these.
          </Toggle>
          <CodeBlock code={claude} language="managed-settings.json" />
          <div className="row wrap">
            <button type="button" className="btn btn-sm" onClick={() => downloadText('managed-settings.json', claude)}>
              Download managed-settings.json
            </button>
          </div>
          <div className="banner banner-info" role="note">
            <div className="small stack" style={{ gap: 'var(--janus-space-1)' }}>
              <span>
                Claude Team or Enterprise: paste these keys into the Claude admin console under Organization settings › Claude
                Code › Managed settings. They reach every signed-in Claude Code, cloud sessions included.
              </span>
              <span>
                Or deploy them with your device management in managed-settings.json ({MANAGED_SETTINGS_PATH.macos},{' '}
                {MANAGED_SETTINGS_PATH.linux}, {MANAGED_SETTINGS_PATH.windows}). If that file already has other settings (such as
                the certificate setting above), add these keys to it.
              </span>
              {transport === 'http' ? <span>Needs Claude Code 2.1.295 or later for “Block if Janus is unreachable”.</span> : null}
            </div>
          </div>
        </>
      ) : tool === 'codex' ? (
        <>
          <Choice
            label="Where Codex reads the checks"
            value={codexPlace}
            options={[
              { id: 'managed', label: 'Managed (requirements.toml)' },
              { id: 'file', label: 'hooks.json' },
            ]}
            onChange={setCodexPlace}
          />
          {codexPlace === 'managed' ? (
            <Toggle checked={managedOnly} onChange={setManagedOnly}>
              Run only the checks your organization deploys (allow_managed_hooks_only).
            </Toggle>
          ) : null}
          <CodeBlock code={codex} language={codexFile} />
          <div className="row wrap">
            <button type="button" className="btn btn-sm" onClick={() => downloadText(codexFile, codex)}>
              Download {codexFile}
            </button>
          </div>
          <div className="banner banner-info" role="note">
            <div className="small stack" style={{ gap: 'var(--janus-space-1)' }}>
              {codexPlace === 'managed' ? (
                <span>
                  Put it in /etc/codex/requirements.toml on macOS and Linux. Codex trusts managed checks without asking and keeps
                  them on even if someone turns hooks off.
                </span>
              ) : (
                <span>
                  Put it in /etc/codex/hooks.json for everyone on a computer, or ~/.codex/hooks.json for one person. Codex asks
                  each person to review and trust these checks once (/hooks in Codex).
                </span>
              )}
              <span>Codex runs these checks with curl and sh, so this setup is for macOS and Linux.</span>
            </div>
          </div>
        </>
      ) : (
        <OtherToolChecks tool={tool} os={os} onOSChange={setOS} publicUrl={publicUrl} blockIfUnreachable={blockIfUnreachable} />
      )}
      <h3 style={{ margin: 0 }}>Each person’s key</h3>
      <p className="small muted" style={{ margin: 0 }}>
        The settings above hold no key. Each person sets {HOOK_KEY_VAR} to their own Janus key, so Janus knows who is asking; a
        per-person script in your device management can do it, or send people to <Link to="/connect">Connect a tool</Link>.
      </p>
      <Choice label="Operating system for the key line" value={os} options={OS_OPTIONS} onChange={setOS} />
      <CodeBlock code={hookKeyLine(os, '')} language={os === 'windows' ? 'PowerShell' : 'Shell'} />
      <p className="small muted" style={{ margin: 0 }}>
        These checks run on each person’s computer. Someone with administrator rights on a computer Janus does not manage can
        remove checks that are not managed; managed settings with “Run only the checks your organization deploys” prevent that.
      </p>
    </section>
  );
}

/** Gemini CLI, Cursor and Copilot CLI: one settings file each, run as curl commands. */
function OtherToolChecks({
  tool,
  os,
  onOSChange,
  publicUrl,
  blockIfUnreachable,
}: {
  tool: 'gemini' | 'cursor' | 'copilot';
  os: DeviceOS;
  onOSChange: (os: DeviceOS) => void;
  publicUrl: string;
  blockIfUnreachable: boolean;
}): ReactNode {
  const input = { publicUrl, blockIfUnreachable };
  const file =
    tool === 'gemini'
      ? {
          name: 'settings.json',
          text: geminiSettingsJson(input),
          system: GEMINI_SYSTEM_SETTINGS_PATH[os],
          user: '~/.gemini/settings.json',
        }
      : tool === 'cursor'
        ? { name: 'hooks.json', text: cursorHooksJson(input), system: CURSOR_HOOKS_PATH[os], user: '~/.cursor/hooks.json' }
        : {
            name: 'janus.json',
            text: copilotHooksJson(input),
            system: COPILOT_POLICY_PATH[os],
            user: '~/.copilot/hooks/janus.json',
          };
  return (
    <>
      <Choice label="Operating system for the file location" value={os} options={OS_OPTIONS} onChange={onOSChange} />
      <CodeBlock code={file.text} language={file.name} />
      <div className="row wrap">
        <button type="button" className="btn btn-sm" onClick={() => downloadText(file.name, file.text)}>
          Download {file.name}
        </button>
      </div>
      <div className="banner banner-info" role="note">
        <div className="small stack" style={{ gap: 'var(--janus-space-1)' }}>
          <span>
            For everyone on a computer, put it at <span className="mono">{file.system}</span>
            {tool === 'gemini' ? ' (if that file already has settings, add the hooks key to it)' : ''}
            {tool === 'copilot'
              ? ' (owned by root, not writable by others; Copilot always runs these, even with hooks turned off)'
              : ''}
            . For one person: <span className="mono">{file.user}</span>.
          </span>
          {tool === 'cursor' ? (
            <span>
              Cursor reads it in the editor and in cursor-agent. Shell command output cannot be withheld in Cursor: Janus warns
              the model instead. Built from Cursor’s documentation; not yet checked against a running Cursor.
            </span>
          ) : null}
          <span>These checks run curl, so this setup is for macOS and Linux. curl must trust Janus’s certificate.</span>
        </div>
      </div>
    </>
  );
}
