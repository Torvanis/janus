package inspectproxy

import "testing"

func TestHostProvider(t *testing.T) {
	for host, want := range map[string]string{
		"api.anthropic.com":                 "anthropic",
		"API.Anthropic.com.":                "anthropic",
		"api.openai.com":                    "openai",
		"chatgpt.com":                       "openai",
		"generativelanguage.googleapis.com": "google",
		"cloudcode-pa.googleapis.com":       "google",
		"api.x.ai":                          "xai",
		"api.mistral.ai":                    "mistral",
		"llm.internal.example":              "",
	} {
		if got := hostProvider(host); got != want {
			t.Errorf("hostProvider(%q) = %q, want %q", host, got, want)
		}
	}
	// Every provider a recognizer names is one hostProvider gives its host,
	// so recognized and side calls on a host group together.
	for _, rec := range DefaultRecognizers() {
		for _, r := range rec.(rules) {
			if got := hostProvider(r.host); got != r.proto.Provider {
				t.Errorf("host %s: recognizer says %q, hostProvider %q", r.host, r.proto.Provider, got)
			}
		}
	}
}

func TestClientApp(t *testing.T) {
	for ua, want := range map[string]string{
		"claude-cli/2.1.327 (external, sdk-cli)": "claude-code",
		"claude-cli/2.1.327 (external, cli)":     "claude-code",
		"claude-code/2.1.327":                    "claude-code",
		"codex_exec/0.50.0 (Linux; x86_64)":      "codex",
		"codex_cli_rs/0.50.0":                    "codex",
		"codex_vscode/0.50.0":                    "codex",
		"GeminiCLI/0.9.0 (linux; x64)":           "gemini-cli",
		"grok-shell/1.0":                         "grok",
		"QwenCode/0.1.0 (darwin; arm64)":         "qwen-code",
		"opencode/0.15.0":                        "opencode",
		"Mistral-Vibe/1.2.0":                     "mistral-vibe",
		"Bun/1.4.4":                              "Bun",
		"curl/8.14.1":                            "curl",
		"":                                       "",
	} {
		if got := clientApp(ua); got != want {
			t.Errorf("clientApp(%q) = %q, want %q", ua, got, want)
		}
	}
}
