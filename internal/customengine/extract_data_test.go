package customengine

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"reflect"
	"strings"
	"testing"
)

func TestExtractText(t *testing.T) {
	got, err := ExtractText([]byte(`{"results":[{"transcript":"hi there"}]}`), "application/json", Result{Type: ResultText, Path: "$.results[0].transcript"})
	if err != nil || got != "hi there" {
		t.Fatalf("path: %q %v", got, err)
	}
	if got, err = ExtractText([]byte(" plain words\n"), "text/plain; charset=utf-8", Result{Type: ResultText}); err != nil || got != "plain words" {
		t.Fatalf("whole body: %q %v", got, err)
	}
	if got, err = ExtractText([]byte(`"quoted"`), "application/json", Result{Type: ResultText}); err != nil || got != "quoted" {
		t.Fatalf("json string: %q %v", got, err)
	}
	if _, err = ExtractText([]byte(`{"text":1}`), "application/json", Result{Type: ResultText}); err == nil {
		t.Fatal("JSON without a path must fail")
	}
	if _, err = ExtractText([]byte(`{"text":1}`), "application/json", Result{Type: ResultText, Path: "$.text"}); err == nil {
		t.Fatal("a number is not text")
	}
}

func TestExtractVectors(t *testing.T) {
	cases := []struct {
		body string
		path string
		want int
		out  [][]float64
		err  string
	}{
		{`{"vectors":[[1,2],[3,4.5]]}`, "$.vectors", 2, [][]float64{{1, 2}, {3, 4.5}}, ""},
		{`[[1,2]]`, "$", 1, [][]float64{{1, 2}}, ""},
		{`{"data":[{"embedding":[1,2]},{"embedding":[3,4]}]}`, "$.data[*].embedding", 2, [][]float64{{1, 2}, {3, 4}}, ""},
		{`{"vector":[0.5,-1]}`, "$.vector", 1, [][]float64{{0.5, -1}}, ""},
		{`{"vectors":[[1,2]]}`, "$.vectors", 2, nil, "1 vectors for 2 inputs"},
		{`{"vectors":[[1,"x"]]}`, "$.vectors", 1, nil, "not a number"},
		{`{"vectors":[[1,2],[3]]}`, "$.vectors", 2, nil, "differ in length"},
		{`{"other":1}`, "$.vectors", 1, nil, "no vectors"},
	}
	for _, c := range cases {
		got, err := ExtractVectors([]byte(c.body), Result{Type: ResultVectors, Path: c.path}, c.want)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: want error %q, got %v", c.body, c.err, err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, c.out) {
			t.Errorf("%s: %v %v", c.body, got, err)
		}
	}
}

func TestExtractScores(t *testing.T) {
	got, err := ExtractScores([]byte(`{"scores":[0.1,0.9,0.5]}`), Result{Type: ResultScores, Path: "$.scores"}, 3)
	if err != nil || !reflect.DeepEqual(got, []Scored{{0, 0.1}, {1, 0.9}, {2, 0.5}}) {
		t.Fatalf("aligned: %v %v", got, err)
	}
	got, err = ExtractScores([]byte(`{"ranking":[{"doc":2,"s":0.8},{"doc":0,"s":0.3}]}`), Result{Type: ResultScores, Path: "$.ranking", Index: "$.doc", Score: "$.s"}, 3)
	if err != nil || !reflect.DeepEqual(got, []Scored{{2, 0.8}, {0, 0.3}}) {
		t.Fatalf("objects: %v %v", got, err)
	}
	got, err = ExtractScores([]byte(`[{"index":1,"relevance_score":0.7}]`), Result{Type: ResultScores, Path: "$", Index: "$.index"}, 2)
	if err != nil || !reflect.DeepEqual(got, []Scored{{1, 0.7}}) {
		t.Fatalf("default score path: %v %v", got, err)
	}
	for body, want := range map[string]string{
		`{"scores":[0.1]}`:                                         "1 scores for 2 documents",
		`{"scores":[{"index":5,"score":1}]}`:                       "names document 5",
		`{"scores":["high", "low"]}`:                               "neither a number nor an object",
		`{"scores":[{"index":0,"score":"x"}]}`:                     "not a number",
		`{"scores":[{"index":0},{"index":0}]}`:                     "no number",
		`{"scores":[{"index":0,"score":1},{"index":0,"score":2}]}`: "scored twice",
	} {
		if _, err := ExtractScores([]byte(body), Result{Type: ResultScores, Path: "$.scores", Index: "$.index"}, 2); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", body, want, err)
		}
	}
}

func TestValidatePhase2Operations(t *testing.T) {
	ok := map[string]string{
		"speech": `{"modalities":{"in":["text"],"out":["audio"]},"operations":{"speech":{
			"request":{"path":"/tts","body":{"text":"{{input}}","speaker":"{{voice}}"}},"response":{"result":{"type":"raw"}},
			"usage":{"characters":"$.chars"},"limits":{"max_input_chars":500}}}}`,
		"transcribe": `{"modalities":{"in":["audio"],"out":["text"]},"operations":{"transcribe":{
			"request":{"path":"/stt","content_type":"multipart","body":{"lang":"{{language}}","name":"{{filename}}"},"files":{"file":{"field":"audio","as":"part"}}},
			"response":{"result":{"type":"text","path":"$.result.transcript"}},"usage":{"seconds":"$.duration"}}}}`,
		"embed": `{"modalities":{"in":["text"],"out":["embedding"]},"operations":{"embed":{
			"request":{"path":"/embed","body":{"text":"{{input}}"}},"response":{"result":{"type":"vectors","path":"$.vector"}},
			"usage":{"tokens":"$.tokens"},"limits":{"one_input_per_call":true}}}}`,
		"rerank": `{"modalities":{"in":["text","documents"],"out":["score"]},"operations":{"rerank":{
			"request":{"path":"/rank","body":{"q":"{{query}}","docs":"{{documents}}","k":"{{top_n}}"}},
			"response":{"result":{"type":"scores","path":"$.ranking","index":"$.doc","score":"$.s"}}}}}`,
	}
	for name, raw := range ok {
		tpl := mustParse(t, raw)
		if _, err := Validate(tpl); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := map[string]struct{ raw, want string }{
		"transcribe raw": {`{"modalities":{"in":["audio"],"out":["text"]},"operations":{"transcribe":{
			"request":{"path":"/stt","content_type":"multipart","files":{"file":{"field":"audio"}}},"response":{"result":{"type":"raw"}}}}}`, `unknown result type "raw" for transcribe; use text`},
		"transcribe no file": {`{"modalities":{"in":["audio"],"out":["text"]},"operations":{"transcribe":{
			"request":{"path":"/stt","body":{"l":"{{language}}"}},"response":{"result":{"type":"text"}}}}}`, "file is required but placed nowhere"},
		"embed no input": {`{"modalities":{"in":["text"],"out":["embedding"]},"operations":{"embed":{
			"request":{"path":"/e","body":{"m":"{{model}}"}},"response":{"result":{"type":"vectors","path":"$.v"}}}}}`, "input is required but placed nowhere"},
		"embed no path": {`{"modalities":{"in":["text"],"out":["embedding"]},"operations":{"embed":{
			"request":{"path":"/e","body":{"t":"{{input}}"}},"response":{"result":{"type":"vectors"}}}}}`, "needs a JSONPath"},
		"rerank no documents": {`{"modalities":{"in":["text","documents"],"out":["score"]},"operations":{"rerank":{
			"request":{"path":"/r","body":{"q":"{{query}}"}},"response":{"result":{"type":"scores","path":"$"}}}}}`, "documents is required but placed nowhere"},
		"speech job": {`{"modalities":{"in":["text"],"out":["audio"]},"operations":{"speech":{
			"request":{"path":"/t","body":{"t":"{{input}}"}},"response":{"mode":"job","result":{"type":"raw"}}}}}`, "job mode is only for images and video"},
		"speech usage unit": {`{"modalities":{"in":["text"],"out":["audio"]},"operations":{"speech":{
			"request":{"path":"/t","body":{"t":"{{input}}"}},"response":{"result":{"type":"raw"}},"usage":{"tokens":"$.t"}}}}`, `unknown usage unit "tokens" for speech; use characters`},
		"one per call on speech": {`{"modalities":{"in":["text"],"out":["audio"]},"operations":{"speech":{
			"request":{"path":"/t","body":{"t":"{{input}}"}},"response":{"result":{"type":"raw"}},"limits":{"one_input_per_call":true}}}}`, "one_input_per_call is only for embed"},
		"index on image": {`{"modalities":{"in":["text"],"out":["image"]},"operations":{"image":{
			"request":{"path":"/i","body":{"p":"{{prompt}}"}},"response":{"result":{"type":"raw","index":"$.i"}}}}}`, "index is only read for a scores result"},
		"prompt in embed": {`{"modalities":{"in":["text"],"out":["embedding"]},"operations":{"embed":{
			"request":{"path":"/e","body":{"t":"{{input}}","p":"{{prompt}}"}},"response":{"result":{"type":"vectors","path":"$.v"}}}}}`, "unknown placeholder {{prompt}} for embed"},
	}
	for name, c := range bad {
		_, err := Validate(mustParse(t, c.raw))
		var ie *InvalidError
		if !errors.As(err, &ie) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
	}
}

func TestRenderPhase2(t *testing.T) {
	tpl := mustParse(t, `{"modalities":{"in":["audio"],"out":["text"]},"operations":{"transcribe":{
		"request":{"path":"/stt","content_type":"multipart","body":{"lang":"{{language}}","prompt":"{{prompt}}"},"files":{"file":{"field":"audio","as":"part"}}},
		"response":{"result":{"type":"text"}}}}}`)
	sec := tpl.Section(OpTranscribe)
	// No prompt is fine (it is optional here); the file is required.
	if _, err := Render(sec, map[string]any{"language": "en"}); err == nil || !strings.Contains(err.Error(), "file is required") {
		t.Fatalf("missing file: %v", err)
	}
	r, err := Render(sec, map[string]any{"file": &File{Data: []byte("RIFFxxxxWAVE"), ContentType: "audio/wav"}})
	if err != nil {
		t.Fatal(err)
	}
	_, params, _ := mime.ParseMediaType(r.ContentType)
	mr := multipart.NewReader(bytes.NewReader(r.Body), params["boundary"])
	parts := map[string]string{}
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(p)
		parts[p.FormName()+"|"+p.FileName()] = string(b)
	}
	if !reflect.DeepEqual(parts, map[string]string{"audio|file.wav": "RIFFxxxxWAVE"}) {
		t.Fatalf("parts %v", parts)
	}

	tpl = mustParse(t, `{"modalities":{"in":["text"],"out":["embedding"]},"operations":{"embed":{
		"request":{"path":"/e","body":{"texts":"{{input}}","joined":"{{input|join}}"}},"response":{"result":{"type":"vectors","path":"$.v"}}}}}`)
	r, err = Render(tpl.Section(OpEmbed), map[string]any{"input": []string{"a", "b"}})
	if err != nil || string(r.Body) != `{"joined":"a,b","texts":["a","b"]}` {
		t.Fatalf("embed body %s %v", r.Body, err)
	}
	if _, err = Render(tpl.Section(OpEmbed), map[string]any{}); err == nil || !strings.Contains(err.Error(), "input is required") {
		t.Fatalf("missing input: %v", err)
	}
}
