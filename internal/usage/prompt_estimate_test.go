package usage

import (
	"strings"
	"testing"
)

func TestPromptTextBytesLeavesOutInlineFiles(t *testing.T) {
	photo := strings.Repeat("iVBORw0K", 500_000) // 4 MB
	for _, tc := range []struct {
		name, body string
		want       int64 // 0: the whole body
		cut        bool
	}{
		{name: "plain chat", body: `{"messages":[{"role":"user","content":"What is \"data:\" in a \\ URL?"}]}`},
		{name: "not JSON", body: "data:image/png;base64," + photo},
		{name: "OpenAI picture", body: `{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + photo + `"}}]}`,
			want: int64(len(`{"content":[{"type":"image_url","image_url":{"url":""}}]}`)) + inlineMediaBytes},
		{name: "Anthropic picture", body: `{"source":{"type":"base64","media_type":"image/png","data":"` + photo + `"}}`,
			want: int64(len(`{"source":{"type":"base64","media_type":"image/png","data":""}}`)) + inlineMediaBytes},
		{name: "two Ollama pictures", body: `{"images":["` + photo + `", "` + photo + `"]}`,
			want: int64(len(`{"images":["", ""]}`)) + 2*inlineMediaBytes},
		{name: "a tiny picture is not made bigger", body: `{"url":"data:image/gif;base64,R0lGODlhAQABAAAAACw="}`},
		{name: "base64 pasted as text is text", body: `{"type":"text","text":"` + photo + `"}`},
		{name: "a long word list is text", body: `{"input":"` + strings.Repeat("lorem ipsum ", 500) + `"}`},
		{name: "cut inside a picture", body: `{"url":"data:image/png;base64,` + photo, cut: true,
			want: int64(len(`{"url":"`)) + inlineMediaBytes},
	} {
		want := tc.want
		if want == 0 {
			want = int64(len(tc.body))
		}
		if got, cut := PromptTextBytes([]byte(tc.body)); got != want || cut != tc.cut {
			t.Errorf("%s: %d bytes, cut %v; want %d, %v", tc.name, got, cut, want, tc.cut)
		}
	}
}

func BenchmarkPromptTextBytes(b *testing.B) {
	body := []byte(`{"url":"data:image/png;base64,` + strings.Repeat("iVBORw0K", 500_000) + `"}`)
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		PromptTextBytes(body)
	}
}
