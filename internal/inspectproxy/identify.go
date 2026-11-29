package inspectproxy

import (
	"strings"

	"github.com/torvanis/janus/internal/clientid"
)

// hostProviders names the vendor behind each default decrypted host, with
// the provider ids the recognizers use. Every call on one of these hosts
// is recorded under its vendor, including side calls (model lists, token
// counts) and refused calls no recognizer matched, so the report never
// files a vendor's own traffic under "Other".
var hostProviders = map[string]string{
	"api.anthropic.com":                 "anthropic",
	"api.openai.com":                    "openai",
	"chatgpt.com":                       "openai",
	"api.x.ai":                          "xai",
	"api.mistral.ai":                    "mistral",
	"generativelanguage.googleapis.com": "google",
	"cloudcode-pa.googleapis.com":       "google",
}

// hostProvider is the provider id of a decrypted host, or "" for a host
// Janus does not know (an operator-added entry in the decrypt list).
func hostProvider(host string) string {
	return hostProviders[strings.ToLower(strings.TrimSuffix(host, "."))]
}

// clientApp is the tool a User-Agent belongs to: a canonical id for the
// tools Janus knows ("claude-code" for both claude-cli/… and
// claude-code/…), otherwise the product token as sent ("Bun" from
// "Bun/1.4.4"). The raw User-Agent is kept separately.
//
// The store's 0090 migration applies the same mapping to rows recorded
// before it; keep the two in step.
func clientApp(ua string) string {
	if id := clientid.KnownTool(ua); id != "" {
		return id
	}
	return truncate(clientid.ProductToken(ua), 64)
}
