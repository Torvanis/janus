package secgw

import (
	"bytes"
	"mime/multipart"
	"strings"
	"testing"
)

func formBody(t *testing.T, build func(*multipart.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	build(mw)
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A multipart media request (vLLM-Omni video job, image edit, transcription)
// is read by its text fields; the uploaded image or audio is never handed to
// the checks as text.
func TestReadRequestMultipartReadsTextNotBinary(t *testing.T) {
	png := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte{0xff, 0x00}, 512)...)
	body := formBody(t, func(mw *multipart.Writer) {
		_ = mw.WriteField("model", "Wan-AI/Wan2.2-TI2V-5B")
		_ = mw.WriteField("prompt", "a fox in the snow, email me at fox@example.com")
		_ = mw.WriteField("negative_prompt", "blurry")
		_ = mw.WriteField("seconds", "4")
		fw, _ := mw.CreateFormFile("input_reference", "ref.png")
		_, _ = fw.Write(png)
		tw, _ := mw.CreateFormFile("notes", "notes.txt")
		_, _ = tw.Write([]byte("an uploaded text file"))
	})
	got := readRequest(body)
	var texts []string
	for _, m := range got.msgs {
		if m.Role != "user" {
			t.Errorf("role %q for %q", m.Role, m.Text)
		}
		texts = append(texts, m.Text)
	}
	joined := strings.Join(texts, "|")
	want := "Wan-AI/Wan2.2-TI2V-5B|a fox in the snow, email me at fox@example.com|blurry|4|ref.png|notes.txt|an uploaded text file"
	if joined != want {
		t.Errorf("texts = %q\nwant    %q", joined, want)
	}
	if strings.Contains(joined, "PNG") || strings.Contains(joined, "--") {
		t.Errorf("binary or framing read as text: %q", joined)
	}
	if got.canRewrite() {
		t.Error("a form cannot be rewritten")
	}

	// Only binary: nothing to judge, and not the raw bytes either.
	onlyAudio := formBody(t, func(mw *multipart.Writer) {
		fw, _ := mw.CreateFormFile("file", "a.wav")
		_, _ = fw.Write(append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), make([]byte, 64)...))
	})
	if read := readRequest(onlyAudio); len(read.msgs) != 1 || read.msgs[0].Text != "a.wav" || len(read.judged()) != 0 {
		t.Errorf("audio upload read as %+v, want its file name alone, for the text checks only", read.msgs)
	}

	// Not a form: one text, as before.
	if msgs := readRequest([]byte("--not a form")).msgs; len(msgs) != 1 || msgs[0].Role != "body" {
		t.Errorf("plain body: %+v", msgs)
	}
}
