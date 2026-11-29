package clientid

import "testing"

// Real User-Agents captured from each tool pointed at Janus.
func TestKnownTool(t *testing.T) {
	for ua, want := range map[string]string{
		"claude-cli/2.1.327 (external, sdk-cli)": ClaudeCode,
		"claude-code/2.1.327":                    ClaudeCode,
		"codex_exec/0.170.0 (Debian 12.0.0; x86_64) unknown (codex_exec; 0.170.0)": Codex,
		"codex_cli_rs/0.50.0": Codex,
		"GeminiCLI-tui/0.68.0/gemini-3.1-pro-preview (linux; x64; terminal)": GeminiCLI,
		"GeminiCLI/0.9.0 (linux; x64)":                                       GeminiCLI,
		"grok-shell/1.0.89 (linux; x86_64)":                                  Grok,
		"QwenCode/0.28.0 (linux; x64)":                                       QwenCode,
		"opencode/1.19.6 ai-sdk/provider-utils/4.0.23":                       OpenCode,
		"Mistral-Vibe/3.1.2":                                                 MistralVibe,
		"OpenAI/Python 2.24.0":                                               "",
		"Bun/1.4.4":                                                          "",
		"curl/8.5.0":                                                         "",
		"":                                                                   "",
	} {
		if got := KnownTool(ua); got != want {
			t.Errorf("KnownTool(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestFromOriginator(t *testing.T) {
	for v, want := range map[string]string{
		"codex_exec": Codex, "codex_cli_rs": Codex, " codex_vscode ": Codex,
		"": "", "something": "",
	} {
		if got := FromOriginator(v); got != want {
			t.Errorf("FromOriginator(%q) = %q, want %q", v, got, want)
		}
	}
}
