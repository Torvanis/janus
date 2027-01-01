package httpapi

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

// Another person's stored response stays out of reach however its id is
// written: escaped, repeated, or anywhere in a body too large to buffer.
func TestStoredObjectCheckReadsWhatTheProviderReads(t *testing.T) {
	restore := maxInMemoryBody
	maxInMemoryBody = 64 << 10
	t.Cleanup(func() { maxInMemoryBody = restore })
	h := newHarness(t)
	_, other := h.otherUser(t, "sub-b", "b@example.com")
	h.upstreamReply = `{"id":"resp_aaaaaaa1","object":"response","output":[],"usage":{"input_tokens":3,"output_tokens":2}}`
	if rec := h.do(http.MethodPost, "/v1/responses", map[string]any{"model": "test-model", "input": "hi"}); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	h.upstreamReply = ""
	long := strings.Repeat("go on ", 40<<10)
	send := func(token, body string) (code int, forwarded bool) {
		before := h.upstreamCount()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		return rec.Code, h.upstreamCount() != before
	}
	for name, body := range map[string]string{
		"plain":       `{"model":"test-model","input":"go on","previous_response_id":"resp_aaaaaaa1"}`,
		"escaped":     `{"model":"test-model","input":"go on","previous_response_id":"\u0072esp_aaaaaaa1"}`,
		"escaped key": `{"model":"test-model","input":"go on","previous_response_\u0069d":"\u0072esp_aaaaaaa1"}`,
		"repeated":    `{"model":"test-model","input":"go on","previous_response_id":"resp_aaaaaaa1","previous_response_id":null}`,
		"large":       `{"model":"test-model","previous_response_id":"resp_aaaaaaa1","input":"` + long + `"}`,
	} {
		if code, forwarded := send(other, body); code != http.StatusNotFound || forwarded {
			t.Errorf("%s: answered %d, forwarded %t", name, code, forwarded)
		}
	}
	// In the part that is not buffered it can only be stopped, not checked.
	late := `{"model":"test-model","input":"` + long + `","previous_response_id":"resp_aaaaaaa1"}`
	if code, _ := send(other, late); code != http.StatusBadRequest {
		t.Errorf("after the large content: answered %d", code)
	}
	for name, body := range map[string]string{
		"own, large":      `{"model":"test-model","previous_response_id":"resp_aaaaaaa1","input":"` + long + `"}`,
		"none, large":     `{"model":"test-model","input":"` + long + `","user_id":"someone"}`,
		"own, escaped id": `{"model":"test-model","previous_response_id":"\u0072esp_aaaaaaa1"}`,
	} {
		if code, forwarded := send(h.token, body); code != http.StatusOK || !forwarded {
			t.Errorf("%s: answered %d, forwarded %t", name, code, forwarded)
		}
	}
}

func TestReferenceScan(t *testing.T) {
	deep := strings.Repeat(`[`, 200) + `"resp_abc12345"` + strings.Repeat(`]`, 200)
	for body, want := range map[string][]string{
		`{"file_id":"file-abc12345"}`:                                             {"file-abc12345"},
		`{"file_ids":["file-abc12345",{"x":"file-def12345"}]}`:                    {"file-abc12345"},
		`{"conversation":{"name":"conv_no123456","id":"conv_abc12345"}}`:          {"conv_abc12345"},
		`{"conversation":{"a":{"b":1},"id":"conv_abc12345"}}`:                     {"conv_abc12345"},
		`{"file_id":{"nested":{"id":"file-abc12345"}}}`:                           nil,
		`{"text":"\"file_id\":\"file-abc12345\"","id":"file-abc12345"}`:           nil,
		`{"text":"\\","file_id":"file-abc12345"}`:                                 {"file-abc12345"},
		`{"file_id":1,"other":"file-abc12345"}`:                                   nil,
		`{"file_id":"file-` + strings.Repeat("a", 600) + `"}`:                     nil,
		`{"` + strings.Repeat("a", 2000) + `_id":"file-abc12345"}`:                {"file-abc12345"},
		`{"x":` + deep + `,"file_id":"file-abc12345"}`:                            {"file-abc12345"},
		`{"file_id":"file-abc12345","a":[{"file_id":"file-abc12345"},[]],"b":{}}`: {"file-abc12345"},
	} {
		whole := referencedObjectIDs([]byte(body))
		scan := &referenceScan{}
		for i := range body { // the same, one byte at a time
			scan.feed([]byte{body[i]})
		}
		if !slices.Equal(whole, want) || !slices.Equal(scan.ids, want) {
			t.Errorf("%.80s: found %v, byte by byte %v, want %v", body, whole, scan.ids, want)
		}
	}
	scan := &referenceScan{}
	scan.feed([]byte(`{"model":"m","file_id":"fi`))
	_, err := io.ReadAll(scan.guard(iotest.OneByteReader(strings.NewReader(`le-abc12345"}`))))
	if !errors.Is(err, errReferenceInTail) {
		t.Errorf("an id split over the buffered part: %v", err)
	}
}
