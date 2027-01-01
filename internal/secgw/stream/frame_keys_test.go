package stream

import (
	"strings"
	"testing"
)

// A key of a tool's data cannot be rewritten: a match that would be redacted
// in it stops the stream, while one in a value next to it is rewritten.
func TestHoldbackStopsAtAMatchInAToolDataKey(t *testing.T) {
	call := func(args map[string]any) []byte {
		return sse(map[string]any{"candidates": []map[string]any{{"index": 0, "content": map[string]any{
			"parts": []map[string]any{{"functionCall": map[string]any{"name": "f", "args": args}}}}}}})
	}
	h := New(64, len(streamSecret), substringScanner(streamSecret, false))
	if res := h.Feed(call(map[string]any{streamSecret: 1})); !res.Cut || len(res.Release) > 0 {
		t.Errorf("key: cut %v, released %q", res.Cut, joined(res.Release))
	}
	h = New(64, len(streamSecret), substringScanner(streamSecret, false))
	res := h.Feed(call(map[string]any{"owner_id": streamSecret}))
	if out := joined(append(res.Release, h.Flush()...)); res.Cut || strings.Contains(out, streamSecret) || !strings.Contains(out, "owner_id") {
		t.Errorf("value: cut %v, released %q", res.Cut, out)
	}
}
