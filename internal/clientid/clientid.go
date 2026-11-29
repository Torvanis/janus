// Package clientid names the coding tool behind a request from what the tool
// itself sends (User-Agent, Codex's originator header). It is a leaf package
// so both the API gateway and the inspecting proxy record the same canonical
// ids without importing one another.
package clientid

import "strings"

// Canonical tool ids. These are stored in usage_event.client_app and
// inspect-proxy rows; the store's 0090 migration maps older rows the same
// way, so keep the two in step.
const (
	ClaudeCode  = "claude-code"
	Codex       = "codex"
	GeminiCLI   = "gemini-cli"
	Grok        = "grok"
	QwenCode    = "qwen-code"
	OpenCode    = "opencode"
	MistralVibe = "mistral-vibe"
)

// ProductToken is the first token of a User-Agent ("claude-cli" from
// "claude-cli/2.1.327 (external, sdk-cli)").
func ProductToken(ua string) string {
	tok := strings.TrimSpace(ua)
	if i := strings.IndexAny(tok, "/ "); i >= 0 {
		tok = tok[:i]
	}
	return tok
}

// KnownTool is the canonical id of a coding tool Janus recognizes from its
// User-Agent product token, or "" when the token belongs to anything else
// (an SDK, curl, a runtime such as Bun).
func KnownTool(ua string) string {
	return knownToken(ProductToken(ua))
}

// FromOriginator maps Codex's originator header ("codex_exec",
// "codex_cli_rs", "codex_vscode") to its canonical id, or "".
func FromOriginator(v string) string {
	return knownToken(strings.TrimSpace(v))
}

func knownToken(tok string) string {
	l := strings.ToLower(tok)
	switch {
	case l == "":
		return ""
	case l == "claude-cli" || l == "claude-code":
		return ClaudeCode
	case strings.HasPrefix(l, "codex"):
		return Codex
	case strings.HasPrefix(l, "geminicli") || l == "gemini-cli":
		return GeminiCLI
	case l == "grok-shell":
		return Grok
	case l == "qwencode":
		return QwenCode
	case l == "opencode":
		return OpenCode
	case l == "mistral-vibe":
		return MistralVibe
	}
	return ""
}
