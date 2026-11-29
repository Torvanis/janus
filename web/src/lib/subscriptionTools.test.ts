import { describe, expect, it } from 'vitest';
import {
  certInstallScript,
  certPaths,
  claudeUserSettings,
  clientAppLabel,
  countOf,
  decisionLabel,
  managedSettingsJson,
  providerLabel,
  proxyUrl,
  reasonLabel,
  scriptFileName,
  toolEnvLines,
} from './subscriptionTools';

const FP = 'AB:CD:EF';
const URL_ = 'https://janus.example.com/inspect-proxy/ca.pem';

describe('generators', () => {
  it('builds the proxy URL with a placeholder until there is a key', () => {
    expect(proxyUrl('pat', '', 'janus-proxy.example.com:3128')).toBe('http://pat:YOUR_JANUS_KEY@janus-proxy.example.com:3128');
    expect(proxyUrl('', 'janus_abc', 'h:1')).toBe('http://janus:janus_abc@h:1');
  });

  it('writes Claude Code managed settings without HTTPS_PROXY', () => {
    expect(managedSettingsJson({ certPath: '/etc/janus/janus-proxy-ca.pem' })).toBe(`{
  "env": {
    "NODE_EXTRA_CA_CERTS": "/etc/janus/janus-proxy-ca.pem"
  }
}
`);
    const full = managedSettingsJson({
      certPath: 'C:\\ProgramData\\Janus\\janus-proxy-ca.pem',
      orgUUID: ' 11111111-2222-3333-4444-555555555555 ',
      disableNonessentialTraffic: true,
    });
    expect(full).toBe(`{
  "env": {
    "NODE_EXTRA_CA_CERTS": "C:\\\\ProgramData\\\\Janus\\\\janus-proxy-ca.pem",
    "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"
  },
  "forceLoginOrgUUID": "11111111-2222-3333-4444-555555555555"
}
`);
    expect(full).not.toContain('HTTPS_PROXY');
  });

  it('gives each tool the certificate in the form it reads', () => {
    const p = certPaths('macos', 'user');
    const proxy = proxyUrl('pat', '', 'h:3128');
    expect(toolEnvLines('macos', 'claude', p, proxy)).toBe(`# Add these lines to ~/.zshrc, then open a new terminal.
export HTTPS_PROXY="http://pat:YOUR_JANUS_KEY@h:3128"
export NODE_EXTRA_CA_CERTS="$HOME/.janus/janus-proxy-ca.pem"
claude
`);
    expect(toolEnvLines('linux', 'codex', certPaths('linux', 'system'), proxy))
      .toBe(`# Add these lines to ~/.bashrc, then open a new terminal.
export HTTPS_PROXY="http://pat:YOUR_JANUS_KEY@h:3128"
export CODEX_CA_CERTIFICATE="/etc/janus/ca-bundle.pem"
codex
`);
    expect(toolEnvLines('windows', 'gemini', certPaths('windows', 'user'), proxy)).toBe(
      `[Environment]::SetEnvironmentVariable('HTTPS_PROXY', "http://pat:YOUR_JANUS_KEY@h:3128", 'User')
[Environment]::SetEnvironmentVariable('NODE_EXTRA_CA_CERTS', "$env:USERPROFILE\\.janus\\janus-proxy-ca.pem", 'User')
# Open a new terminal, then run: gemini
`,
    );
    const other = toolEnvLines('linux', 'other', p, proxy);
    expect(other).toContain('export SSL_CERT_FILE="$HOME/.janus/ca-bundle.pem"');
    expect(other).toContain('export REQUESTS_CA_BUNDLE="$HOME/.janus/ca-bundle.pem"');
  });

  it('puts literal paths in the Claude Code user settings file', () => {
    const json = claudeUserSettings(certPaths('linux', 'user'), 'http://a:b@h:1', 'linux');
    expect(JSON.parse(json)).toEqual({
      env: { HTTPS_PROXY: 'http://a:b@h:1', NODE_EXTRA_CA_CERTS: '/home/YOU/.janus/janus-proxy-ca.pem' },
    });
  });

  it('install scripts refuse a certificate with the wrong fingerprint', () => {
    const mac = certInstallScript('macos', 'system', { url: URL_, sha256: FP });
    expect(mac).toContain(`URL='${URL_}'`);
    expect(mac).toContain(`SHA256='${FP}'`);
    expect(mac).toContain('openssl x509 -noout -fingerprint -sha256');
    expect(mac).toContain('if [ "$got" != "$SHA256" ]; then');
    expect(mac).toContain('security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain');
    expect(mac).toContain('DIR="/Library/Application Support/Janus"');

    const linux = certInstallScript('linux', 'system', { url: URL_, sha256: FP });
    expect(linux).toContain('update-ca-certificates');
    expect(linux).toContain('update-ca-trust extract');
    expect(linux).toContain('ln -sf /etc/ssl/certs/ca-certificates.crt "$DIR/ca-bundle.pem"');

    const linuxUser = certInstallScript('linux', 'user', { url: URL_, sha256: FP });
    expect(linuxUser).not.toContain('update-ca-certificates');
    expect(linuxUser).toContain('DIR="$HOME/.janus"');

    const win = certInstallScript('windows', 'user', { url: URL_, sha256: FP });
    expect(win).toContain("$Sha256 = 'AB:CD:EF'");
    expect(win).toContain('if ($got -ne $Sha256) { Remove-Item $Cert; throw');
    expect(win).toContain('Import-Certificate -FilePath $Cert -CertStoreLocation Cert:\\CurrentUser\\Root');
    expect(certInstallScript('windows', 'system', { url: URL_, sha256: FP })).toContain('Cert:\\LocalMachine\\Root | Out-Null');
    expect(scriptFileName('windows', 'system')).toBe('install-janus-certificate-windows.ps1');
    expect(scriptFileName('macos', 'user')).toBe('install-janus-certificate-for-me-macos.sh');
  });
});

describe('countOf', () => {
  it('uses the singular for exactly one and the plural otherwise', () => {
    expect(countOf(1, 'person', 'people')).toBe('1 person');
    expect(countOf(0, 'person', 'people')).toBe('0 people');
    expect(countOf(2, 'day', 'days')).toBe('2 days');
    expect(countOf(1200, 'call', 'calls')).toBe(`${(1200).toLocaleString()} calls`);
  });
});

describe('labels', () => {
  it('names tools, providers, decisions and reasons in plain words', () => {
    expect(clientAppLabel('claude-code')).toBe('Claude Code');
    expect(clientAppLabel('claude-cli')).toBe('Claude Code');
    expect(clientAppLabel('codex')).toBe('Codex');
    expect(clientAppLabel('gemini-cli')).toBe('Gemini CLI');
    expect(clientAppLabel('qwen-code')).toBe('Qwen Code');
    expect(clientAppLabel('Bun')).toBe('Bun runtime');
    expect(clientAppLabel('codex_cli_rs')).toBe('Codex');
    expect(clientAppLabel('')).toBe('Not reported');
    expect(clientAppLabel('my-tool')).toBe('my-tool');
    expect(providerLabel('openai')).toBe('OpenAI');
    expect(providerLabel('')).toBe('Other');
    expect(decisionLabel('block')).toBe('Blocked');
    expect(decisionLabel('')).toBe('Not checked');
    expect(reasonLabel('subscription_tools_blocked')).toBe('Turned off for their group');
    expect(reasonLabel('child_safety')).toBe('Child Safety');
    expect(reasonLabel('observed:pii')).toBe('Noted: personal information');
    expect(reasonLabel('custom_rule')).toBe('Custom rule');
  });
});
