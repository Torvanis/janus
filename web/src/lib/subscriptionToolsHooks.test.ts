import { describe, expect, it } from 'vitest';
import {
  claudeHooksSettings,
  codexHookCommand,
  codexHooksJson,
  codexRequirementsToml,
  hookEndpoint,
  hookKeyLine,
  hookStepLabel,
  reasonLabel,
} from './subscriptionTools';

const BASE = 'https://janus.example.com/';

// Golden outputs for the built-in tool check generators. The shapes were
// checked against the real Claude Code 2.1.327 and Codex 0.170.0.
describe('built-in tool check generators', () => {
  it('names the endpoint under the public URL', () => {
    expect(hookEndpoint(BASE, 'claude-code')).toBe('https://janus.example.com/api/v1/hooks/claude-code');
    expect(hookEndpoint('http://127.0.0.1:18131', 'codex')).toBe('http://127.0.0.1:18131/api/v1/hooks/codex');
  });

  it('writes Claude Code http hooks for prompts, tool calls and tool output', () => {
    expect(
      claudeHooksSettings({
        publicUrl: BASE,
        blockIfUnreachable: true,
        transport: 'http',
        limitHookUrls: true,
        managedOnly: true,
      }),
    ).toBe(`{
  "hooks": {
    "UserPromptSubmit": [
      {
        "hooks": [
          {
            "type": "http",
            "url": "https://janus.example.com/api/v1/hooks/claude-code",
            "headers": {
              "Authorization": "Bearer $JANUS_API_KEY"
            },
            "allowedEnvVars": [
              "JANUS_API_KEY"
            ],
            "timeout": 30,
            "onFailure": "block",
            "statusMessage": "Checking with Janus"
          }
        ]
      }
    ],
    "PreToolUse": [
      {
        "hooks": [
          {
            "type": "http",
            "url": "https://janus.example.com/api/v1/hooks/claude-code",
            "headers": {
              "Authorization": "Bearer $JANUS_API_KEY"
            },
            "allowedEnvVars": [
              "JANUS_API_KEY"
            ],
            "timeout": 30,
            "onFailure": "block",
            "statusMessage": "Checking with Janus"
          }
        ]
      }
    ],
    "PostToolUse": [
      {
        "hooks": [
          {
            "type": "http",
            "url": "https://janus.example.com/api/v1/hooks/claude-code",
            "headers": {
              "Authorization": "Bearer $JANUS_API_KEY"
            },
            "allowedEnvVars": [
              "JANUS_API_KEY"
            ],
            "timeout": 30,
            "onFailure": "block",
            "statusMessage": "Checking with Janus"
          }
        ]
      }
    ]
  },
  "httpHookAllowedEnvVars": [
    "JANUS_API_KEY"
  ],
  "allowedHttpHookUrls": [
    "https://janus.example.com/api/v1/hooks/*"
  ],
  "allowManagedHooksOnly": true
}
`);
  });

  it('lets a Claude Code step through when Janus is unreachable only when asked, and adds no locks by default', () => {
    const doc = JSON.parse(claudeHooksSettings({ publicUrl: BASE, blockIfUnreachable: false, transport: 'http' })) as Record<
      string,
      unknown
    >;
    expect(JSON.stringify(doc)).toContain('"onFailure":"continue"');
    expect(doc.allowManagedHooksOnly).toBeUndefined();
    expect(doc.allowedHttpHookUrls).toBeUndefined();
    expect(Object.keys(doc.hooks as object)).toEqual(['UserPromptSubmit', 'PreToolUse', 'PostToolUse']);
  });

  it('gives Codex a curl command that stops the step when Janus cannot answer', () => {
    expect(codexHookCommand({ publicUrl: BASE, blockIfUnreachable: true })).toBe(
      'curl -sSf --max-time 28 -X POST -H "Authorization: Bearer $JANUS_API_KEY" -H "Content-Type: application/json" ' +
        '--data-binary @- https://janus.example.com/api/v1/hooks/codex || ' +
        '{ echo "Janus could not check this step (is JANUS_API_KEY set?), so it was stopped." >&2; exit 2; }',
    );
    expect(codexHookCommand({ publicUrl: BASE, blockIfUnreachable: false })).toMatch(/hooks\/codex \|\| true$/);
  });

  it('writes Codex hooks.json', () => {
    const doc = JSON.parse(codexHooksJson({ publicUrl: BASE, blockIfUnreachable: true })) as {
      hooks: Record<string, { hooks: Record<string, unknown>[] }[]>;
    };
    expect(Object.keys(doc.hooks)).toEqual(['UserPromptSubmit', 'PreToolUse', 'PostToolUse']);
    for (const groups of Object.values(doc.hooks)) {
      expect(groups).toEqual([
        {
          hooks: [
            {
              type: 'command',
              command: codexHookCommand({ publicUrl: BASE, blockIfUnreachable: true }),
              timeout: 30,
              statusMessage: 'Checking with Janus',
            },
          ],
        },
      ]);
    }
  });

  it('writes the managed Codex requirements.toml', () => {
    const toml = codexRequirementsToml({ publicUrl: BASE, blockIfUnreachable: true, managedOnly: true });
    expect(toml.split('\n').slice(0, 9)).toEqual([
      '# Janus built-in checks for Codex. Put this in /etc/codex/requirements.toml.',
      'allow_managed_hooks_only = true',
      '',
      '[features]',
      'hooks = true',
      '',
      '[hooks]',
      'managed_dir = "/etc/codex"',
      '',
    ]);
    expect(toml).toContain(`[[hooks.PreToolUse]]

[[hooks.PreToolUse.hooks]]
type = "command"
command = 'curl -sSf --max-time 28 -X POST -H "Authorization: Bearer $JANUS_API_KEY"`);
    expect(toml.match(/\[\[hooks\.\w+\.hooks\]\]/g)).toEqual([
      '[[hooks.UserPromptSubmit.hooks]]',
      '[[hooks.PreToolUse.hooks]]',
      '[[hooks.PostToolUse.hooks]]',
    ]);
    expect(codexRequirementsToml({ publicUrl: BASE, blockIfUnreachable: false })).not.toContain('allow_managed_hooks_only');
  });

  it('gives a person the key line for their OS', () => {
    expect(hookKeyLine('linux', '')).toBe(
      '# Add this line to ~/.bashrc, then open a new terminal.\nexport JANUS_API_KEY="YOUR_JANUS_KEY"\n',
    );
    expect(hookKeyLine('windows', 'janus_x')).toBe(`[Environment]::SetEnvironmentVariable('JANUS_API_KEY', "janus_x", 'User')\n`);
  });

  it('names hook steps and reasons in plain words', () => {
    expect(hookStepLabel('PreToolUse', 'Bash')).toBe('Before a tool runs: Bash');
    expect(hookStepLabel('UserPromptSubmit', '')).toBe('Prompt');
    expect(reasonLabel('warned:secrets')).toBe('Flagged in tool output: secrets');
    expect(reasonLabel('policy_check_unavailable')).toBe('Policy check unavailable');
  });
});
