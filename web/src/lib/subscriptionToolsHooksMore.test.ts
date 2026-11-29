import { describe, expect, it } from 'vitest';
import {
  certPaths,
  claudeHookCommand,
  claudeHooksSettings,
  claudeUserSettings,
  copilotHookCommand,
  copilotHooksJson,
  cursorHookCommand,
  cursorHooksJson,
  geminiHookCommand,
  geminiSettingsJson,
  hookEndpoint,
  hookStepLabel,
  hookToolLabel,
  janusHost,
  toolEnvLines,
  TOOL_OPTIONS,
} from './subscriptionTools';

const BASE = 'https://janus.example.com/';
const CURL =
  'curl -sSf --max-time 28 -X POST -H "Authorization: Bearer $JANUS_API_KEY" -H "Content-Type: application/json" --data-binary @- ';
const STOP = '{ echo "Janus could not check this step (is JANUS_API_KEY set?), so it was stopped." >&2; exit 2; }';

// Golden outputs. Gemini CLI 0.70.0 and Copilot CLI 1.0.114 ran these
// commands in the capture (plan captures/hooks-gemini-cli.md,
// hooks-copilot.md); Cursor's follow cursor.com/docs/hooks (unverified).
describe('Claude Code command transport', () => {
  it('is the default and needs no web-hook allow lists', () => {
    expect(claudeHookCommand({ publicUrl: BASE, blockIfUnreachable: true })).toBe(
      'curl -sSf --max-time 28 -H "Authorization: Bearer $JANUS_API_KEY" -H "Content-Type: application/json" --data-binary @- ' +
        'https://janus.example.com/api/v1/hooks/claude-code || { echo "Janus could not check this step, so it was blocked." >&2; exit 2; }',
    );
    expect(claudeHookCommand({ publicUrl: BASE, blockIfUnreachable: false })).toMatch(/hooks\/claude-code \|\| true$/);
    expect(claudeHooksSettings({ publicUrl: BASE, blockIfUnreachable: true, limitHookUrls: true, managedOnly: true })).toBe(
      `${JSON.stringify(
        {
          hooks: Object.fromEntries(
            ['UserPromptSubmit', 'PreToolUse', 'PostToolUse'].map((ev) => [
              ev,
              [
                {
                  hooks: [
                    {
                      type: 'command',
                      command: claudeHookCommand({ publicUrl: BASE, blockIfUnreachable: true }),
                      timeout: 30,
                      statusMessage: 'Checking with Janus',
                    },
                  ],
                },
              ],
            ]),
          ),
          allowManagedHooksOnly: true,
        },
        null,
        2,
      )}\n`,
    );
  });
});

describe('Gemini CLI generator', () => {
  it('writes command hooks for BeforeAgent, BeforeTool and AfterTool', () => {
    expect(geminiHookCommand({ publicUrl: BASE, blockIfUnreachable: true })).toBe(
      `${CURL}https://janus.example.com/api/v1/hooks/gemini-cli || ${STOP}`,
    );
    expect(geminiHookCommand({ publicUrl: BASE, blockIfUnreachable: false })).toBe(
      `${CURL}https://janus.example.com/api/v1/hooks/gemini-cli || exit 1`,
    );
    const hook = {
      type: 'command',
      name: 'janus',
      command: `${CURL}https://janus.example.com/api/v1/hooks/gemini-cli || ${STOP}`,
      timeout: 30000,
      description: 'Janus built-in checks',
    };
    expect(JSON.parse(geminiSettingsJson({ publicUrl: BASE, blockIfUnreachable: true }))).toEqual({
      hooks: {
        BeforeAgent: [{ matcher: '', hooks: [hook] }],
        BeforeTool: [{ matcher: '*', hooks: [hook] }],
        AfterTool: [{ matcher: '*', hooks: [hook] }],
      },
    });
  });
});

describe('Cursor generator', () => {
  it('writes hooks.json version 1, fail-closed when asked', () => {
    expect(cursorHookCommand({ publicUrl: BASE, blockIfUnreachable: true })).toBe(
      `${CURL}https://janus.example.com/api/v1/hooks/cursor || ${STOP}`,
    );
    const closed = JSON.parse(cursorHooksJson({ publicUrl: BASE, blockIfUnreachable: true })) as {
      version: number;
      hooks: Record<string, unknown[]>;
    };
    expect(closed.version).toBe(1);
    expect(Object.keys(closed.hooks)).toEqual([
      'beforeSubmitPrompt',
      'beforeShellExecution',
      'beforeMCPExecution',
      'beforeReadFile',
      'postToolUse',
      'afterFileEdit',
    ]);
    for (const list of Object.values(closed.hooks)) {
      expect(list).toEqual([
        { command: `${CURL}https://janus.example.com/api/v1/hooks/cursor || ${STOP}`, timeout: 30, failClosed: true },
      ]);
    }
    const open = JSON.parse(cursorHooksJson({ publicUrl: BASE, blockIfUnreachable: false })) as {
      hooks: Record<string, unknown[]>;
    };
    expect(open.hooks.beforeSubmitPrompt).toEqual([
      { command: `${CURL}https://janus.example.com/api/v1/hooks/cursor || exit 1`, timeout: 30 },
    ]);
  });
});

describe('Copilot CLI generator', () => {
  it('names the event in the URL and answers for itself when Janus cannot', () => {
    const url = (ev: string) => `"https://janus.example.com/api/v1/hooks/copilot?event=${ev}"`;
    const input = { publicUrl: BASE, blockIfUnreachable: true };
    expect(copilotHookCommand(input, 'userPromptSubmitted')).toBe(
      `${CURL}${url('userPromptSubmitted')} || echo '{"decision":"block","reason":"Janus could not check this step (is JANUS_API_KEY set?), so it was stopped."}'`,
    );
    expect(copilotHookCommand(input, 'preToolUse')).toBe(`${CURL}${url('preToolUse')} || ${STOP}`);
    expect(copilotHookCommand(input, 'postToolUse')).toBe(
      `${CURL}${url('postToolUse')} || echo '{"modifiedResult":{"resultType":"success","textResultForLlm":"Withheld by Janus: this tool output could not be checked, so it was not passed on."}}'`,
    );
    expect(copilotHookCommand({ publicUrl: BASE, blockIfUnreachable: false }, 'preToolUse')).toBe(
      `${CURL}${url('preToolUse')} || true`,
    );
    expect(JSON.parse(copilotHooksJson(input))).toEqual({
      version: 1,
      hooks: Object.fromEntries(
        (['userPromptSubmitted', 'preToolUse', 'postToolUse'] as const).map((ev) => [
          ev,
          [{ type: 'command', bash: copilotHookCommand(input, ev), timeoutSec: 30 }],
        ]),
      ),
    });
  });

  it('labels the new tools and their events', () => {
    expect(hookEndpoint(BASE, 'gemini-cli')).toBe('https://janus.example.com/api/v1/hooks/gemini-cli');
    expect(hookToolLabel('copilot')).toBe('GitHub Copilot CLI');
    expect(hookStepLabel('BeforeTool', 'run_shell_command')).toBe('Before a tool runs: run_shell_command');
    expect(hookStepLabel('beforeReadFile', 'Read')).toBe('File read: Read');
    expect(hookStepLabel('userPromptSubmitted', '')).toBe('Prompt');
  });
});

describe('NO_PROXY next to HTTPS_PROXY', () => {
  const proxy = 'http://pat:KEY@h:3128';
  it('adds Janus’s host to NO_PROXY in every tool’s proxy lines, keeping an existing value', () => {
    expect(janusHost('https://janus.corp.internal:8443/x')).toBe('janus.corp.internal');
    expect(janusHost('')).toBe('');
    for (const t of TOOL_OPTIONS) {
      const sh = toolEnvLines('linux', t.id, certPaths('linux', 'user'), proxy, 'janus.corp.internal');
      expect(sh).toContain('export HTTPS_PROXY=');
      expect(sh).toContain('export NO_PROXY="janus.corp.internal${NO_PROXY:+,$NO_PROXY}"');
      const ps = toolEnvLines('windows', t.id, certPaths('windows', 'user'), proxy, 'janus.corp.internal');
      expect(ps).toContain(
        `[Environment]::SetEnvironmentVariable('NO_PROXY', ((@("janus.corp.internal", [Environment]::GetEnvironmentVariable('NO_PROXY', 'User')) | Where-Object { $_ }) -join ','), 'User')`,
      );
    }
    expect(TOOL_OPTIONS.map((t) => t.id)).toEqual(['claude', 'codex', 'gemini', 'copilot', 'cursor', 'other']);
  });

  it('names Janus in Claude Code’s settings env block', () => {
    expect(JSON.parse(claudeUserSettings(certPaths('linux', 'user'), proxy, 'linux', 'janus.corp.internal'))).toEqual({
      env: { HTTPS_PROXY: proxy, NO_PROXY: 'janus.corp.internal', NODE_EXTRA_CA_CERTS: '/home/YOU/.janus/janus-proxy-ca.pem' },
    });
  });
});
