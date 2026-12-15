package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"reflect"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/usage"
)

const customSpeechTemplate = `{
 "modalities": {"in": ["text"], "out": ["audio"]},
 "operations": {"speech": {
   "request": {"method": "POST", "path": "/api/tts", "body": {"text": "{{input}}", "speaker": "{{voice}}"}},
   "response": {"result": {"type": "raw"}, "error": "$.problem"},
   "limits": {"max_input_chars": 40}
 }}
}`

const customTranscribeTemplate = `{
 "modalities": {"in": ["audio"], "out": ["text"]},
 "operations": {"transcribe": {
   "request": {"method": "POST", "path": "/api/stt", "content_type": "multipart", "body": {"lang": "{{language}}"},
     "files": {"file": {"field": "audio", "as": "part"}}},
   "response": {"result": {"type": "text", "path": "$.result.transcript"}},
   "usage": {"seconds": "$.duration"}
 }}
}`

const customEmbedTemplate = `{
 "modalities": {"in": ["text"], "out": ["embedding"]},
 "operations": {"embed": {
   "request": {"method": "POST", "path": "/api/embed", "body": {"texts": "{{input}}"}},
   "response": {"result": {"type": "vectors", "path": "$.vectors"}},
   "usage": {"tokens": "$.tokens"}
 }}
}`

const customEmbedOneTemplate = `{
 "modalities": {"in": ["text"], "out": ["embedding"]},
 "operations": {"embed": {
   "request": {"method": "POST", "path": "/api/embed1", "body": {"text": "{{input}}"}},
   "response": {"result": {"type": "vectors", "path": "$.vector"}},
   "limits": {"one_input_per_call": true}
 }}
}`

const customRerankTemplate = `{
 "modalities": {"in": ["text", "documents"], "out": ["score"]},
 "operations": {"rerank": {
   "request": {"method": "POST", "path": "/api/rank", "body": {"q": "{{query}}", "docs": "{{documents}}"}},
   "response": {"result": {"type": "scores", "path": "$.ranking", "index": "$.doc", "score": "$.s"}}
 }}
}`

// audioRequest is a transcription upload of a WAV file.
func audioRequest(t *testing.T, token string, fields map[string]string, audio []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="clip.wav"`)
	h.Set("Content-Type", "audio/wav")
	fw, _ := mw.CreatePart(h)
	_, _ = fw.Write(audio)
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func TestCustomEngineSpeech(t *testing.T) {
	rg := newCustomRig(t)
	rg.addModel(t, "voice-one", customSpeechTemplate, usage.LineCharacters, 15)

	rec := rg.do(http.MethodPost, "/v1/audio/speech", map[string]any{"model": "voice-one", "input": "Hello there", "voice": "amy", "speed": 1.2})
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "audio/") || !bytes.Equal(rec.Body.Bytes(), customEngineTestWAV()) {
		t.Fatalf("speech: %d %s %d bytes", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	if body, _ := rg.engine.last(); body["text"] != "Hello there" || body["speaker"] != "amy" {
		t.Fatalf("engine got %v", body)
	}
	if got := rec.Header().Get("Janus-Ignored-Params"); got != "speed" {
		t.Fatalf("Janus-Ignored-Params = %q", got)
	}
	evs := rg.events(t, "/v1/audio/speech")
	if len(evs) != 1 || evs[0].Modality != adapter.ModalityTTS || evs[0].BilledQuantity != 11 || evs[0].AccountingMode != usage.AccountingMeasured ||
		evs[0].CostNano != 11*15*usage.NanoPerUSD/1_000_000 {
		t.Fatalf("event: %+v", evs)
	}
	// The engine refuses: 400 with its message.
	rec = rg.do(http.MethodPost, "/v1/audio/speech", map[string]any{"model": "voice-one", "input": "forbidden"})
	if rec.Code != http.StatusBadRequest || errorOf(rec).Message != "The engine refused the request: text is not allowed here" {
		t.Fatalf("refusal: %d %s", rec.Code, rec.Body.String())
	}
	// limits.max_input_chars.
	rec = rg.do(http.MethodPost, "/v1/audio/speech", map[string]any{"model": "voice-one", "input": strings.Repeat("a", 41)})
	if rec.Code != http.StatusBadRequest || errorOf(rec).Param != "input" || !strings.Contains(errorOf(rec).Message, "at most 40") {
		t.Fatalf("too long: %d %s", rec.Code, rec.Body.String())
	}
	// An endpoint the template does not offer.
	rec = rg.do(http.MethodPost, "/v1/embeddings", map[string]any{"model": "voice-one", "input": "x"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "It offers POST /v1/audio/speech") {
		t.Fatalf("not offered: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCustomEngineTranscription(t *testing.T) {
	rg := newCustomRig(t)
	rg.addModel(t, "ears", customTranscribeTemplate, usage.LineAudioMinute, 0.006)
	wav := customEngineTestWAV()
	send := func(fields map[string]string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		rg.handler.ServeHTTP(rr, audioRequest(t, rg.token, fields, wav))
		return rr
	}

	rec := send(map[string]string{"model": "ears", "language": "en"})
	if rec.Code != http.StatusOK {
		t.Fatalf("transcribe: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["text"] != "hello world" || strings.Contains(rec.Body.String(), "transcript") {
		t.Fatalf("answer: %s", rec.Body.String())
	}
	rg.engine.mu.Lock()
	audio, lang, name := rg.engine.parts["audio"], string(rg.engine.parts["lang"]), string(rg.engine.parts["audio.filename"])
	rg.engine.mu.Unlock()
	if !bytes.Equal(audio, wav) || lang != "en" || name != "clip.wav" {
		t.Fatalf("engine parts: audio %d bytes, lang %q, filename %q", len(audio), lang, name)
	}
	// Billed by the seconds the engine reported (2.5 s), not the WAV's 1 s.
	evs := rg.events(t, "/v1/audio/transcriptions")
	if len(evs) != 1 || evs[0].Modality != adapter.ModalitySTT || math.Abs(evs[0].BilledQuantity-2.5/60) > 1e-9 ||
		evs[0].TokensIn != 3 || evs[0].AccountingMode != usage.AccountingUpstream || evs[0].CostNano != int64(math.Round(2.5/60*0.006*float64(usage.NanoPerUSD))) {
		t.Fatalf("event: %+v", evs)
	}

	rec = send(map[string]string{"model": "ears", "response_format": "text"})
	if rec.Code != http.StatusOK || rec.Body.String() != "hello world" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("text: %d %q %s", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	rec = send(map[string]string{"model": "ears", "response_format": "verbose_json", "language": "de"})
	out = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || out["task"] != "transcribe" || out["language"] != "de" || out["duration"] != 2.5 || out["text"] != "hello world" {
		t.Fatalf("verbose_json: %d %s", rec.Code, rec.Body.String())
	}
	rec = send(map[string]string{"model": "ears", "response_format": "srt"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(errorOf(rec).Message, "can only return text or JSON") {
		t.Fatalf("srt: %d %s", rec.Code, rec.Body.String())
	}
	// No file.
	rr := httptest.NewRecorder()
	rg.handler.ServeHTTP(rr, multipartRequest(t, rg.token, "/v1/audio/transcriptions", map[string]string{"model": "ears"}, "", nil))
	if rr.Code != http.StatusBadRequest || errorOf(rr).Param != "file" {
		t.Fatalf("no file: %d %s", rr.Code, rr.Body.String())
	}

	// Without a usage path the WAV header measures the audio (1 s).
	rg.addModel(t, "ears-plain", strings.Replace(customTranscribeTemplate, `"usage": {"seconds": "$.duration"}`, `"limits": {}`, 1), usage.LineAudioMinute, 0.006)
	if rec := send(map[string]string{"model": "ears-plain"}); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "usage") {
		t.Fatalf("plain: %d %s", rec.Code, rec.Body.String())
	}
	var plain []float64
	for _, e := range rg.events(t, "/v1/audio/transcriptions") {
		if e.ModelName == "ears-plain" {
			plain = append(plain, e.BilledQuantity)
		}
	}
	if len(plain) != 1 || math.Abs(plain[0]-1.0/60) > 1e-9 {
		t.Fatalf("plain billed %v", plain)
	}
}

func TestCustomEngineEmbeddings(t *testing.T) {
	rg := newCustomRig(t)
	rg.addModel(t, "vec", customEmbedTemplate, usage.LineRequest, 0.001)
	rg.addModel(t, "vec-one", customEmbedOneTemplate, usage.LineRequest, 0.001)

	rec := rg.do(http.MethodPost, "/v1/embeddings", map[string]any{"model": "vec", "input": []string{"hi", "world"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("embed: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Object string `json:"object"`
		Model  string `json:"model"`
		Data   []struct {
			Object    string          `json:"object"`
			Index     int             `json:"index"`
			Embedding json.RawMessage `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens int64 `json:"prompt_tokens"`
			TotalTokens  int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Object != "list" || out.Model != "vec" || len(out.Data) != 2 || out.Data[1].Object != "embedding" || out.Data[1].Index != 1 ||
		string(out.Data[1].Embedding) != "[5,0.25,-1]" || out.Usage.PromptTokens != 14 || out.Usage.TotalTokens != 14 {
		t.Fatalf("answer: %s", rec.Body.String())
	}
	if body, _ := rg.engine.last(); len(body["texts"].([]any)) != 2 {
		t.Fatalf("engine got %v", body)
	}
	evs := rg.events(t, "/v1/embeddings")
	if len(evs) != 1 || evs[0].TokensIn != 14 || evs[0].AccountingMode != usage.AccountingUpstream || evs[0].Modality != adapter.ModalityEmbedding {
		t.Fatalf("event: %+v", evs)
	}

	// One string stays a string; base64 is float32 little-endian.
	rec = rg.do(http.MethodPost, "/v1/embeddings", map[string]any{"model": "vec", "input": "abc", "encoding_format": "base64"})
	if body, _ := rg.engine.last(); body["texts"] != "abc" {
		t.Fatalf("engine got %v", body)
	}
	// An engine that only takes a list: {{input|list}} wraps one string.
	listTemplate := strings.Replace(customEmbedTemplate, `"{{input}}"`, `"{{input|list}}"`, 1)
	rg.addModel(t, "vec-list", listTemplate, usage.LineRequest, 0.001)
	if rec := rg.do(http.MethodPost, "/v1/embeddings", map[string]any{"model": "vec-list", "input": "abc"}); rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	if body, _ := rg.engine.last(); !reflect.DeepEqual(body["texts"], []any{"abc"}) {
		t.Fatalf("engine got %v, want a one-item list", body)
	}
	var b64 struct {
		Data []struct {
			Embedding string `json:"embedding"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &b64)
	raw, err := base64.StdEncoding.DecodeString(b64.Data[0].Embedding)
	if err != nil || len(raw) != 12 || math.Float32frombits(binary.LittleEndian.Uint32(raw)) != 3 || math.Float32frombits(binary.LittleEndian.Uint32(raw[8:])) != -1 {
		t.Fatalf("base64: %v %s", err, rec.Body.String())
	}

	// Token arrays are refused.
	if rec := rg.do(http.MethodPost, "/v1/embeddings", map[string]any{"model": "vec", "input": []any{[]int{1, 2}}}); rec.Code != http.StatusBadRequest || errorOf(rec).Param != "input" {
		t.Fatalf("token arrays: %d %s", rec.Code, rec.Body.String())
	}

	// One input per call: three calls, estimated tokens.
	before := len(rg.engine.bodies)
	rec = rg.do(http.MethodPost, "/v1/embeddings", map[string]any{"model": "vec-one", "input": []string{"a", "bb", "ccc"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("one per call: %d %s", rec.Code, rec.Body.String())
	}
	out.Data = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if len(rg.engine.bodies)-before != 3 || len(out.Data) != 3 || string(out.Data[2].Embedding) != "[3,0.5]" {
		t.Fatalf("one per call: %d calls, %s", len(rg.engine.bodies)-before, rec.Body.String())
	}
	var one []int64
	for _, e := range rg.events(t, "/v1/embeddings") {
		if e.ModelName == "vec-one" {
			if e.AccountingMode != usage.AccountingBytes || e.TokensIn != out.Usage.PromptTokens || e.TokensOut != 0 {
				t.Fatalf("estimated event %+v, answer usage %d", e, out.Usage.PromptTokens)
			}
			one = append(one, e.TokensIn)
		}
	}
	if len(one) != 1 || one[0] == 0 {
		t.Fatalf("estimated events %v", one)
	}
}

func TestCustomEngineRerank(t *testing.T) {
	rg := newCustomRig(t)
	rg.addModel(t, "ranker", customRerankTemplate, usage.LineRequest, 0.001)

	rec := rg.do(http.MethodPost, "/v1/rerank", map[string]any{"model": "ranker", "query": "red fruit",
		"documents": []any{"apple", map[string]any{"text": "banana"}, "cherry"}, "top_n": 2, "return_documents": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("rerank: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Model   string `json:"model"`
		Results []struct {
			Index    int     `json:"index"`
			Score    float64 `json:"relevance_score"`
			Document *struct {
				Text string `json:"text"`
			} `json:"document"`
		} `json:"results"`
		Usage struct {
			TotalTokens int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Model != "ranker" || len(out.Results) != 2 || out.Results[0].Index != 0 || out.Results[0].Score != 0.9 || out.Results[0].Document.Text != "apple" ||
		out.Results[1].Index != 2 || out.Results[1].Document.Text != "cherry" || out.Usage.TotalTokens == 0 {
		t.Fatalf("answer: %s", rec.Body.String())
	}
	if body, _ := rg.engine.last(); body["q"] != "red fruit" || len(body["docs"].([]any)) != 3 {
		t.Fatalf("engine got %v", body)
	}
	if got := rec.Header().Get("Janus-Ignored-Params"); got != "top_n" {
		t.Fatalf("Janus-Ignored-Params = %q", got)
	}
	rec = rg.do(http.MethodPost, "/v1/rerank", map[string]any{"model": "ranker", "query": "q", "documents": []string{"apple", "banana", "cherry"}})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "document") || strings.Count(rec.Body.String(), "relevance_score") != 3 {
		t.Fatalf("no documents: %d %s", rec.Code, rec.Body.String())
	}
	evs := rg.events(t, "/v1/rerank")
	if len(evs) != 2 || evs[0].AccountingMode != usage.AccountingBytes || evs[0].TokensIn == 0 {
		t.Fatalf("events: %+v", evs)
	}
	if rec := rg.do(http.MethodPost, "/v1/rerank", map[string]any{"model": "ranker", "query": "q"}); rec.Code != http.StatusBadRequest || errorOf(rec).Param != "documents" {
		t.Fatalf("no documents: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCustomEngineAdminTestPhase2Operations(t *testing.T) {
	rg := newCustomRig(t)
	admin := rg.adminSession(t)
	cases := []struct {
		op, tpl, kind string
		check         func(n map[string]any) bool
	}{
		{customengine.OpSpeech, customSpeechTemplate, "audio", func(n map[string]any) bool {
			m := n["media"].([]any)[0].(map[string]any)
			return strings.HasPrefix(m["preview_data_url"].(string), "data:audio/")
		}},
		{customengine.OpTranscribe, customTranscribeTemplate, "text", func(n map[string]any) bool {
			return n["text"] == "hello world" && n["usage"].(map[string]any)["seconds"] == 2.5
		}},
		{customengine.OpEmbed, customEmbedTemplate, "vectors", func(n map[string]any) bool {
			first := n["first"].([]any)
			return n["count"] == float64(2) && n["dims"] == float64(3) && len(first) == 3 && first[0] == float64(5)
		}},
		{customengine.OpEmbed, customEmbedOneTemplate, "vectors", func(n map[string]any) bool { return n["count"] == float64(2) }},
		{customengine.OpRerank, customRerankTemplate, "scores", func(n map[string]any) bool {
			s := n["scores"].([]any)
			return len(s) == 3 && s[0].(map[string]any)["index"] == float64(0) && s[1].(map[string]any)["index"] == float64(2)
		}},
	}
	for _, c := range cases {
		rec := rg.doAsSession(admin, http.MethodPost, rg.adminPath("/test"), map[string]any{"template": json.RawMessage(c.tpl), "operation": c.op})
		out := ceBody(t, rec)
		n, _ := out["normalized"].(map[string]any)
		if rec.Code != http.StatusOK || len(out["errors"].([]any)) != 0 || n == nil || n["kind"] != c.kind || !c.check(n) {
			t.Fatalf("%s test: %d %s", c.op, rec.Code, rec.Body.String())
		}
	}
	// The sample WAV reached the engine; nothing was billed.
	rg.engine.mu.Lock()
	audio := rg.engine.parts["audio"]
	rg.engine.mu.Unlock()
	if !bytes.Equal(audio, customEngineTestWAV()) || len(customEngineTestWAV()) != 44+32000 {
		t.Fatalf("sample audio: %d bytes", len(audio))
	}
	for _, p := range []string{"/v1/audio/speech", "/v1/audio/transcriptions", "/v1/embeddings", "/v1/rerank"} {
		if evs := rg.events(t, p); len(evs) != 0 {
			t.Fatalf("%s billed: %+v", p, evs)
		}
	}
	// An engine refusal shows as an error.
	rec := rg.doAsSession(admin, http.MethodPost, rg.adminPath("/test"), map[string]any{"template": json.RawMessage(customSpeechTemplate), "operation": "speech",
		"inputs": map[string]any{"input": "forbidden"}})
	if out := ceBody(t, rec); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "HTTP 422: text is not allowed here") || out["status"] != float64(422) {
		t.Fatalf("refusal: %d %s", rec.Code, rec.Body.String())
	}
}
