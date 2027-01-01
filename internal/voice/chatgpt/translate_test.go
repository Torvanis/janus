//go:build !fips

package chatgpt

import (
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

func TestSessionKeepsTheNewestAndInstructsFirst(t *testing.T) {
	var input []any
	for i := range 200 {
		input = append(input, map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": strings.Repeat("x", 300) + string(rune('0'+i%10))}}})
	}
	raw, _ := json.Marshal(map[string]any{"type": "session.start", "session": map[string]any{"model": "m", "instructions": "Be brief.", "input": input, "tools": "x"}})
	s, err := session(raw)
	if err != nil {
		t.Fatal(err)
	}
	items := s["initial_items"].([]message)
	if items[0].Role != "developer" || items[0].Content[0].Text != "Be brief." {
		t.Errorf("first item: %+v", items[0])
	}
	size := 0
	for _, m := range items {
		size += len(m.Content[0].Text)
	}
	if size > maxOpening || size < maxOpening-400 || !strings.HasSuffix(items[len(items)-1].Content[0].Text, "9") {
		t.Errorf("%d items of %d bytes", len(items), size)
	}
	if _, known := s["tools"]; known {
		t.Error("an unknown setting was passed on")
	}
	raw, _ = json.Marshal(map[string]any{"session": map[string]any{"instructions": strings.Repeat("x", maxOpening+1)}})
	if _, err := session(raw); err == nil {
		t.Error("instructions that do not fit were accepted")
	}
}

func TestPieces(t *testing.T) {
	for _, text := range []string{"", "short", strings.Repeat("word ", 300), strings.Repeat("ß", 900), strings.Repeat("a", 1200)} {
		got := pieces(text, maxAppend)
		if strings.Join(got, "") != text {
			t.Errorf("%.20q was damaged", text)
		}
		for _, p := range got {
			if len(p) > maxAppend || !json.Valid([]byte(`"`+p+`"`)) || strings.ContainsRune(p, 0xFFFD) {
				t.Errorf("%.20q: piece of %d bytes", text, len(p))
			}
		}
	}
}

// The events of the real calls, with their ids replaced.
func TestFromPlan(t *testing.T) {
	for raw, want := range map[string]string{
		`{"end_ms":1600,"item":{"id":"i","text":" How","type":"input_transcript"},"start_ms":1400,"type":"input_transcript.added"}`:                                                    `{"delta":" How","end_ms":1600,"start_ms":1400,"type":"session.input_transcript.delta"}`,
		`{"item":{"content":[{"text":"q","type":"input_text"}],"handoff_id":"handoff_1","id":"i","target":"client","type":"delegation"},"offset_ms":5400,"type":"delegation.created"}`: `{"delegation":{"id":"i"},"offset_ms":5400,"type":"session.delegation.created"}`,
		`{"item":{"id":"i","target":"other"},"type":"delegation.created"}`:                                                                                                             ``,
		`{"type":"session.usage.updated","usage":{"audio_duration_ms":13800,"backend_model_usage":[]},"usage_limit":{"reset_seconds":null,"status":null}}`:                             `{"type":"session.usage.updated","usage":{"seconds":13.8}}`,
		`{"reason":"client_request","type":"session.closed","usage":{"audio_duration_ms":31600,"backend_model_usage":[]}}`:                                                             `{"reason":"client_request","type":"session.closed","usage":{"seconds":31.6}}`,
		`{"reason":"client_request","type":"session.closed","usage":{"some_new_unit":3}}`:                                                                                              `{"reason":"client_request","type":"session.closed"}`,
		`{"delta":"AAAA","end_ms":400,"start_ms":200,"type":"session.output_audio.delta"}`:                                                                                             `{"delta":"AAAA","type":"session.output_audio.delta"}`,
		`{"audio":"AAAA","type":"session.input_audio.append"}`:                                                                                                                         ``,
		`{"type":"turn.done","turn":{}}`: ``,
		`[]`:                             ``,
	} {
		if _, got := fromPlan([]byte(raw)); string(got) != want {
			t.Errorf("%s\n got %s\nwant %s", raw, got, want)
		}
	}
}

func TestMicrophone(t *testing.T) {
	loud := func(frames int) []byte {
		b := make([]byte, 2*frameSize*frames)
		for i := range frameSize * frames {
			binary.LittleEndian.PutUint16(b[2*i:], 5000)
		}
		return b
	}
	heard := func(m *microphone, frames int) (n int) {
		out := make([]byte, 4*frameSize)
		for range frames {
			if m.frame(out); binary.LittleEndian.Uint16(out[4*frameSize-2:]) == 5000 {
				n++
			}
		}
		return n
	}
	m := &microphone{}
	m.push(loud(2))
	if n := heard(m, 5); n != 0 {
		t.Errorf("%d frames before the cushion was full", n)
	}
	m.push(loud(1))
	if n := heard(m, 5); n != 3 {
		t.Errorf("%d of 3 frames", n)
	}
	// After a stall the pauses go and the speech stays.
	m.push(make([]byte, 2*frameSize*100))
	m.push(loud(5))
	if n := heard(m, 16); n != 5 {
		t.Errorf("%d of 5 frames within a third of a second of a two second stall", n)
	}
	m.push(loud(3000))
	if len(m.waiting) != longest {
		t.Errorf("%d samples wait", len(m.waiting))
	}
}
