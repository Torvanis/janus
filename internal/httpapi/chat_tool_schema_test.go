package httpapi

import (
	"encoding/json"
	"strings"
	"testing"
)

// A tool with only optional parameters must send "required": [] — xAI's
// strict schema check refuses null, which broke every Grok chat once
// search_chats (no required parameters) was offered.
func TestFnToolRequiredIsNeverNull(t *testing.T) {
	b, err := json.Marshal(fnTool("x", "y", map[string]any{"q": map[string]any{"type": "string"}}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"required":null`) || !strings.Contains(string(b), `"required":[]`) {
		t.Fatalf("tool def = %s", b)
	}
}
