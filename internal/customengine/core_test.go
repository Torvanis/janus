package customengine

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func mustParse(t *testing.T, raw string) *Template {
	t.Helper()
	tpl, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return tpl
}

func TestPathSubset(t *testing.T) {
	var doc any
	_ = json.Unmarshal([]byte(`{"a":{"b":1,"x-y":"q"},"list":[{"u":"one"},{"u":"two"}],"out":["p","q"]}`), &doc)
	cases := []struct {
		path string
		want []any
	}{
		{"$", []any{doc}},
		{"$.a.b", []any{1.0}},
		{`$.a["x-y"]`, []any{"q"}},
		{`$['a']['b']`, []any{1.0}},
		{"$.a.x-y", []any{"q"}},
		{"$.list[1].u", []any{"two"}},
		{"$.list[*].u", []any{"one", "two"}},
		{"$.out[0]", []any{"p"}},
		{"$.out[5]", nil},
		{"$.missing.b", nil},
		{"$.a.b.c", nil},
	}
	for _, c := range cases {
		p, err := Compile(c.path)
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		if got := p.Get(doc); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v want %v", c.path, got, c.want)
		}
	}
	for _, bad := range []string{"", "a.b", "$..a", "$.a[?(@.x)]", "$.a[-1]", "$.a[1:2]", "$.a[", `$["a]`, "$.", "$a", "$.a b"} {
		if _, err := Compile(bad); err == nil {
			t.Errorf("%q compiled", bad)
		}
	}
	p, _ := Compile("$.a[*].b")
	if !p.HasWildcard() {
		t.Fatal("wildcard not reported")
	}
}

func imageSection(t *testing.T, body string) *Section {
	t.Helper()
	tpl := mustParse(t, `{"modalities":{"in":["text"],"out":["image"]},"operations":{"image":{
		"request":{"method":"POST","path":"/v1/{{model}}/gen","body":`+body+`},
		"response":{"result":{"type":"raw"}},
		"params":{"seed":{"default":7},"steps":{"min":1,"max":50}},
		"limits":{"size_multiple":16,"max_n":4}}}}`)
	return tpl.Operations[OpImage]
}

func decodeBody(t *testing.T, r *Rendered) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Body, &m); err != nil {
		t.Fatalf("body %s: %v", r.Body, err)
	}
	return m
}

func TestRenderTypedAndString(t *testing.T) {
	s := imageSection(t, `{"prompt":"{{prompt}}","w":"{{width}}","h":"{{height|string}}","label":"a {{prompt}} at {{size}}",
		"neg":"{{negative_prompt}}","seed":"{{seed}}","steps":"{{steps|int}}","n":"{{n}}","fixed":3,"list":["{{negative_prompt}}","x"],
		"opts":{"g":"{{guidance|number}}"}}`)
	r, err := Render(s, map[string]any{"prompt": "a cat", "size": "1000x520", "model": "flux/dev", "steps": "20.4", "guidance": "3.5", "n": 2})
	if err != nil {
		t.Fatal(err)
	}
	if r.Method != "POST" || r.Path != "/v1/flux%2Fdev/gen" || r.ContentType != "application/json" {
		t.Fatalf("rendered %+v", r)
	}
	m := decodeBody(t, r)
	want := map[string]any{"prompt": "a cat", "w": 992.0, "h": "512", "label": "a a cat at 992x512", "seed": 7.0,
		"steps": 20.0, "n": 2.0, "fixed": 3.0, "list": []any{"x"}, "opts": map[string]any{"g": 3.5}}
	if !reflect.DeepEqual(m, want) {
		t.Fatalf("body\n got %v\nwant %v", m, want)
	}
	if r.Values[PhWidth] != 992 || r.Values[PhSize] != "992x512" {
		t.Fatalf("values %v", r.Values)
	}
}

func TestRenderErrors(t *testing.T) {
	s := imageSection(t, `{"prompt":"{{prompt}}","steps":"{{steps}}","n":"{{n}}"}`)
	for name, vals := range map[string]map[string]any{
		"prompt":   {"model": "m"},
		"steps":    {"prompt": "x", "model": "m", "steps": 99},
		"n":        {"prompt": "x", "model": "m", "n": 5},
		"size":     {"prompt": "x", "model": "m", "size": "big"},
		"model":    {"prompt": "x"},
		"tooSmall": {"prompt": "x", "model": "m", "size": "8x8"},
	} {
		_, err := Render(s, vals)
		var ie *InputError
		if !errors.As(err, &ie) {
			t.Errorf("%s: want InputError, got %v", name, err)
		}
	}
	// Required param inside a longer string.
	s = imageSection(t, `{"p":"say {{prompt}}"}`)
	if _, err := Render(s, map[string]any{"model": "m"}); err == nil {
		t.Fatal("missing prompt in string accepted")
	}
}

func TestTransforms(t *testing.T) {
	f := File{Data: []byte("PNGDATA"), ContentType: "image/png"}
	b64 := base64.StdEncoding.EncodeToString(f.Data)
	cases := []struct {
		in   any
		tr   string
		want any
	}{
		{12, "string", "12"},
		{"3.5", "number", 3.5},
		{"3.6", "int", int64(4)},
		{f, "base64", b64},
		{"hi", "base64", "aGk="},
		{f, "data_url", "data:image/png;base64," + b64},
		{map[string]any{"a": 1}, "json", `{"a":1}`},
		{[]string{"a", "b"}, "first", "a"},
		{[]string{"a", "b"}, "join", "a,b"},
		{[]any{"a", 2}, "join", "a,2"},
		{"x", "first", "x"},
		{"x", "list", []any{"x"}},
		{[]string{"a", "b"}, "list", []string{"a", "b"}},
	}
	for _, c := range cases {
		got, err := applyTransform(c.in, c.tr)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v|%s = %v, %v; want %v", c.in, c.tr, got, err, c.want)
		}
	}
	for _, bad := range []struct {
		in any
		tr string
	}{{"abc", "number"}, {"abc", "int"}, {"plain", "data_url"}, {[]string{}, "first"}, {"x", "nope"}} {
		if _, err := applyTransform(bad.in, bad.tr); err == nil {
			t.Errorf("%v|%s accepted", bad.in, bad.tr)
		}
	}
}

func TestRenderFilesAndContentTypes(t *testing.T) {
	img := File{Data: []byte("IMG"), ContentType: "image/png"}
	// JSON with base64 file in a nested field and data_url transform.
	tpl := mustParse(t, `{"modalities":{"in":["text","image"],"out":["image"]},"operations":{"image_edit":{
		"request":{"path":"/edit","body":{"prompt":"{{prompt}}","ref":"{{image|data_url}}"},
			"files":{"image":{"field":"input.init_image"}}},
		"response":{"result":{"type":"base64","path":"$.image"}}}}}`)
	r, err := Render(tpl.Operations[OpImageEdit], map[string]any{"prompt": "p", "image": img})
	if err != nil {
		t.Fatal(err)
	}
	m := decodeBody(t, r)
	if m["input"].(map[string]any)["init_image"] != "SU1H" || m["ref"] != "data:image/png;base64,SU1H" {
		t.Fatalf("body %v", m)
	}
	// Multipart with a file part.
	tpl = mustParse(t, `{"modalities":{"in":["text","image"],"out":["image"]},"operations":{"image_edit":{
		"request":{"path":"/edit","content_type":"multipart","body":{"prompt":"{{prompt}}","n":"{{n}}","opt":"{{seed}}"},
			"files":{"image":{"field":"image","as":"part"}}},
		"response":{"result":{"type":"raw"}}}}}`)
	r, err = Render(tpl.Operations[OpImageEdit], map[string]any{"prompt": "p", "n": 2, "image": &img})
	if err != nil {
		t.Fatal(err)
	}
	mt, params, _ := mime.ParseMediaType(r.ContentType)
	if mt != "multipart/form-data" {
		t.Fatal(r.ContentType)
	}
	mr := multipart.NewReader(bytes.NewReader(r.Body), params["boundary"])
	got := map[string]string{}
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(p)
		got[p.FormName()+"|"+p.FileName()] = string(b)
	}
	want := map[string]string{"prompt|": "p", "n|": "2", "image|image.png": "IMG"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parts %v", got)
	}
	// Missing required file.
	if _, err := Render(tpl.Operations[OpImageEdit], map[string]any{"prompt": "p"}); err != nil {
		// image is not marked required in params: omitted silently.
		t.Fatal(err)
	}
	// Form body.
	tpl = mustParse(t, `{"modalities":{"in":["text"],"out":["image"]},"operations":{"image":{
		"request":{"path":"/f","content_type":"form","body":{"prompt":"{{prompt}}","w":"{{width}}"}},
		"response":{"result":{"type":"raw"}}}}}`)
	r, err = Render(tpl.Operations[OpImage], map[string]any{"prompt": "a b", "width": 64, "height": 64})
	if err != nil {
		t.Fatal(err)
	}
	q, _ := url.ParseQuery(string(r.Body))
	if r.ContentType != "application/x-www-form-urlencoded" || q.Get("prompt") != "a b" || q.Get("w") != "64" {
		t.Fatalf("form %s %s", r.ContentType, r.Body)
	}
}

func TestResolveFrames(t *testing.T) {
	s := &Section{Limits: Limits{FramesRule: "4k+1", DefaultFPS: 16, MaxFrames: 121}}
	v, err := s.Resolve(map[string]any{"seconds": 5})
	if err != nil {
		t.Fatal(err)
	}
	if v[PhFrames] != 81 || v[PhFPS] != 16.0 {
		t.Fatalf("values %v", v)
	}
	v, err = s.Resolve(map[string]any{"frames": 33})
	if err != nil || v[PhSeconds] != 2.0 {
		t.Fatalf("values %v %v", v, err)
	}
	if _, err := s.Resolve(map[string]any{"seconds": 10}); err == nil {
		t.Fatal("too many frames accepted")
	}
	if _, _, err := ParseFramesRule("4x+1"); err == nil {
		t.Fatal("bad rule parsed")
	}
	if st, off, _ := ParseFramesRule("8k"); st != 8 || off != 0 {
		t.Fatal(st, off)
	}
}

func TestRenderCallAndUnmapped(t *testing.T) {
	m, p, err := RenderCall(Call{Path: "/jobs/{{job_id}}/x"}, map[string]any{"job_id": "a/b c"})
	if err != nil || m != "GET" || p != "/jobs/a%2Fb%20c/x" {
		t.Fatal(m, p, err)
	}
	if _, _, err := RenderCall(Call{Path: "/jobs/{{job_id}}"}, nil); err == nil {
		t.Fatal("missing job id accepted")
	}
	s := imageSection(t, `{"prompt":"{{prompt}}","w":"{{width}}"}`)
	s.Params["guidance"] = Param{Unmapped: "refuse"}
	ign, err := s.CheckUnmapped([]string{"prompt", "size", "seed", "steps"})
	if err != nil || !reflect.DeepEqual(ign, []string{"seed", "steps"}) {
		t.Fatal(ign, err)
	}
	if _, err := s.CheckUnmapped([]string{"guidance"}); err == nil {
		t.Fatal("refused param accepted")
	}
}

func TestExtractResult(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\nrest")
	b64 := base64.StdEncoding.EncodeToString(png)
	// raw
	got, err := ExtractResult(png, "", Result{Type: ResultRaw}, "")
	if err != nil || len(got) != 1 || got[0].ContentType != "image/png" {
		t.Fatal(got, err)
	}
	got, _ = ExtractResult([]byte("vid"), "video/mp4; x=y", Result{Type: ResultRaw}, "")
	if got[0].ContentType != "video/mp4" {
		t.Fatal(got)
	}
	// base64
	body := []byte(`{"data":[{"b64_json":"` + b64 + `"},{"b64_json":"` + b64 + `"}],"url":"https://x/y.png","du":"data:image/webp;base64,` + b64 + `","out":["u1","u2"]}`)
	got, err = ExtractResult(body, "application/json", Result{Type: ResultBase64, Path: "$.data[0].b64_json"}, "")
	if err != nil || len(got) != 1 || !bytes.Equal(got[0].Bytes, png) {
		t.Fatal(got, err)
	}
	// result_many
	got, err = ExtractResult(body, "", Result{Type: ResultBase64}, "$.data[*].b64_json")
	if err != nil || len(got) != 2 {
		t.Fatal(got, err)
	}
	// url
	got, err = ExtractResult(body, "", Result{Type: ResultURL, Path: "$.url"}, "")
	if err != nil || got[0].URL != "https://x/y.png" {
		t.Fatal(got, err)
	}
	// array of urls flattens
	got, err = ExtractResult(body, "", Result{Type: ResultURL, Path: "$.out"}, "")
	if err != nil || len(got) != 2 || got[1].URL != "u2" {
		t.Fatal(got, err)
	}
	// data_url
	got, err = ExtractResult(body, "", Result{Type: ResultDataURL, Path: "$.du"}, "")
	if err != nil || got[0].ContentType != "image/webp" || !bytes.Equal(got[0].Bytes, png) {
		t.Fatal(got, err)
	}
	for name, c := range map[string]struct {
		body string
		r    Result
	}{
		"missing":  {`{}`, Result{Type: ResultURL, Path: "$.url"}},
		"notjson":  {`<html>`, Result{Type: ResultURL, Path: "$.url"}},
		"notb64":   {`{"x":"%%%"}`, Result{Type: ResultBase64, Path: "$.x"}},
		"notdata":  {`{"x":"abc"}`, Result{Type: ResultDataURL, Path: "$.x"}},
		"notstr":   {`{"x":5}`, Result{Type: ResultURL, Path: "$.x"}},
		"emptyraw": {``, Result{Type: ResultRaw}},
	} {
		if _, err := ExtractResult([]byte(c.body), "", c.r, ""); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestExtractHelpersAndJob(t *testing.T) {
	doc, err := DecodeJSON([]byte(`{"id":12345678901234567,"status":"Succeeded","p":0.5,"err":{"message":"boom"},"dur":"4.5","n":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := ExtractString(doc, "$.id"); s != "12345678901234567" {
		t.Fatal(s)
	}
	if s, _ := ExtractString(doc, "$.err"); s != "boom" {
		t.Fatal(s)
	}
	if f, ok := ExtractNumber(doc, "$.dur"); !ok || f != 4.5 {
		t.Fatal(f)
	}
	if u := Usage(doc, map[string]string{"seconds": "$.dur", "images": "$.n"}); u["seconds"] != 4.5 || u["images"] != 2 {
		t.Fatal(u)
	}
	j := &Job{ID: "$.id", Status: "$.status", Done: []string{"succeeded"}, Failed: []string{"failed"}, Progress: "$.p", Error: "$.err"}
	if id, err := JobID(doc, j); err != nil || id != "12345678901234567" {
		t.Fatal(id, err)
	}
	st := ReadJobStatus(doc, j)
	if st.State != JobDone || st.Progress != 50 {
		t.Fatal(st)
	}
	doc2, _ := DecodeJSON([]byte(`{"status":"FAILED","err":"bad prompt","p":42}`))
	st = ReadJobStatus(doc2, j)
	if st.State != JobFailed || st.Error != "bad prompt" || st.Progress != 42 {
		t.Fatal(st)
	}
	doc3, _ := DecodeJSON([]byte(`{"status":"queued"}`))
	if st = ReadJobStatus(doc3, j); st.State != JobRunning || st.Progress != -1 {
		t.Fatal(st)
	}
	if _, err := JobID(doc3, j); err == nil {
		t.Fatal("missing id accepted")
	}
	if msg := ErrorMessage([]byte(`{"detail":"nope"}`), "$.missing"); msg != "nope" {
		t.Fatal(msg)
	}
	if msg := ErrorMessage([]byte(`plain failure`), ""); msg != "plain failure" {
		t.Fatal(msg)
	}
}

func TestJobRefRoundTrip(t *testing.T) {
	tpl := mustParse(t, validVideoJob)
	s := tpl.Operations[OpVideo]
	enc, err := NewJobRef(tpl, s, "eng-1", "wan", 3).Encode()
	if err != nil {
		t.Fatal(err)
	}
	ref, err := DecodeJobRef(enc)
	if err != nil || ref.EngineID != "eng-1" || ref.Version != 3 || ref.Job.Poll.Path != "/api/jobs/{{job_id}}" || ref.MaxResponseBytes != DefaultMaxResponseBytes {
		t.Fatal(ref, err)
	}
	if _, err := DecodeJobRef("plain-id"); err == nil {
		t.Fatal("plain id decoded")
	}
}

const validVideoJob = `{"modalities":{"in":["text","image"],"out":["video"]},"operations":{"video":{
	"request":{"method":"POST","path":"/api/generate","body":{"prompt":"{{prompt}}","frames":"{{frames}}","image":"{{image|data_url}}"}},
	"response":{"mode":"job","error":"$.detail","job":{"id":"$.job_id","poll":{"method":"GET","path":"/api/jobs/{{job_id}}"},
		"status":"$.status","done":["completed"],"failed":["failed"],"progress":"$.progress","error":"$.error",
		"result":{"type":"url","path":"$.output.url"},"cancel":{"method":"POST","path":"/api/jobs/{{job_id}}/cancel"}}},
	"usage":{"seconds":"$.duration"},
	"limits":{"frames_rule":"4k+1","default_fps":16,"max_frames":121}}}}`

func TestValidate(t *testing.T) {
	if w, err := Validate(mustParse(t, validVideoJob)); err != nil {
		t.Fatalf("valid template refused: %v (warnings %v)", err, w)
	}
	mutate := func(f func(m map[string]any)) *Template {
		var m map[string]any
		_ = json.Unmarshal([]byte(validVideoJob), &m)
		f(m)
		b, _ := json.Marshal(m)
		return mustParse(t, string(b))
	}
	video := func(m map[string]any) map[string]any {
		return m["operations"].(map[string]any)["video"].(map[string]any)
	}
	req := func(m map[string]any) map[string]any { return video(m)["request"].(map[string]any) }
	job := func(m map[string]any) map[string]any {
		return video(m)["response"].(map[string]any)["job"].(map[string]any)
	}
	cases := map[string]struct {
		f    func(m map[string]any)
		want string
	}{
		"absolute path":   {func(m map[string]any) { req(m)["path"] = "https://evil.example/x" }, "start with a single /"},
		"scheme in path":  {func(m map[string]any) { req(m)["path"] = "/x?u=http://a" }, "scheme or host"},
		"dotdot":          {func(m map[string]any) { req(m)["path"] = "/a/../admin" }, ".. segments"},
		"protocol rel":    {func(m map[string]any) { req(m)["path"] = "//evil/x" }, "single /"},
		"unknown ph":      {func(m map[string]any) { req(m)["body"] = map[string]any{"prompt": "{{prompt}}", "x": "{{cfg}}"} }, "unknown placeholder {{cfg}}"},
		"job_id in body":  {func(m map[string]any) { req(m)["body"] = map[string]any{"prompt": "{{prompt}}", "x": "{{job_id}}"} }, "unknown placeholder {{job_id}}"},
		"unknown tr":      {func(m map[string]any) { req(m)["body"] = map[string]any{"prompt": "{{prompt|upper}}"} }, "unknown transform"},
		"malformed":       {func(m map[string]any) { req(m)["body"] = map[string]any{"prompt": "{{prompt}}", "x": "{{ bad"} }, "malformed"},
		"missing prompt":  {func(m map[string]any) { req(m)["body"] = map[string]any{"frames": "{{frames}}"} }, "prompt is required but placed nowhere"},
		"missing req par": {func(m map[string]any) { video(m)["params"] = map[string]any{"seed": map[string]any{"required": true}} }, "seed is required"},
		"secret header":   {func(m map[string]any) { req(m)["headers"] = map[string]any{"X-Api-Key": "abc"} }, "credential"},
		"auth header":     {func(m map[string]any) { req(m)["headers"] = map[string]any{"Authorization": "Bearer x"} }, "credential"},
		"cf access":       {func(m map[string]any) { req(m)["headers"] = map[string]any{"CF-Access-Client-Id": "x"} }, "credential"},
		"bearer value":    {func(m map[string]any) { req(m)["headers"] = map[string]any{"X-Thing": "Bearer abc"} }, "credential"},
		"bad header name": {func(m map[string]any) { req(m)["headers"] = map[string]any{"X Bad": "v"} }, "not a valid header name"},
		"chat as a job": {func(m map[string]any) {
			m["modalities"] = map[string]any{"in": []any{"text"}, "out": []any{"video", "text"}}
			m["operations"].(map[string]any)["chat"] = video(m)
		}, "chat answers at once; job mode is only for images and video"},
		"op not in modalities": {func(m map[string]any) { m["modalities"] = map[string]any{"in": []any{"text"}, "out": []any{"image"}} }, "do not include video"},
		"job no id":            {func(m map[string]any) { delete(job(m), "id") }, "job id is required"},
		"job no poll":          {func(m map[string]any) { delete(job(m), "poll") }, "poll call is required"},
		"job no status":        {func(m map[string]any) { delete(job(m), "status") }, "job status is required"},
		"job no done":          {func(m map[string]any) { delete(job(m), "done") }, "status values that mean done"},
		"job no result":        {func(m map[string]any) { delete(job(m), "result") }, "result type is required"},
		"job missing section":  {func(m map[string]any) { delete(video(m)["response"].(map[string]any), "job") }, "needs a job section"},
		"bad jsonpath":         {func(m map[string]any) { job(m)["status"] = "status" }, "must start with $"},
		"wildcard outside":     {func(m map[string]any) { job(m)["status"] = "$.a[*]" }, "only allowed in result_many"},
		"bad modality": {func(m map[string]any) {
			m["modalities"] = map[string]any{"in": []any{"text"}, "out": []any{"video", "smell"}}
		}, "unknown output modality"},
		"fetch host url": {func(m map[string]any) { m["fetch_hosts"] = []any{"https://cdn.example.com"} }, "not a hostname"},
		"frames rule":    {func(m map[string]any) { video(m)["limits"] = map[string]any{"frames_rule": "four"} }, "frames_rule"},
		"part not multipart": {func(m map[string]any) {
			req(m)["files"] = map[string]any{"image": map[string]any{"field": "img", "as": "part"}}
		}, "need content_type multipart"},
		"mask in video": {func(m map[string]any) { req(m)["files"] = map[string]any{"mask": map[string]any{"field": "m"}} }, "video does not take mask"},
		"big job": {func(m map[string]any) {
			job(m)["done"] = []any{strings.Repeat("d", 5000)}
		}, "too large to travel"},
		"unknown param": {func(m map[string]any) { video(m)["params"] = map[string]any{"cfg": map[string]any{}} }, "unknown parameter"},
	}
	for name, c := range cases {
		_, err := Validate(mutate(c.f))
		var ie *InvalidError
		if !errors.As(err, &ie) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want error containing %q, got %v", name, c.want, err)
		}
	}
	// Parse-level refusals.
	for name, raw := range map[string]string{
		"unknown op":    `{"modalities":{"in":["text"],"out":["image"]},"operations":{"paint":{}}}`,
		"unknown field": `{"modalities":{"in":["text"],"out":["image"]},"operations":{},"extra":1}`,
		"empty":         ``,
		"too big":       `{"x":"` + strings.Repeat("a", MaxTemplateBytes) + `"}`,
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	// Warnings: no length placed.
	w, err := Validate(mutate(func(m map[string]any) { req(m)["body"] = map[string]any{"prompt": "{{prompt}}"} }))
	if err != nil || len(w) == 0 || !strings.Contains(strings.Join(w, "|"), "length") {
		t.Fatalf("warnings %v err %v", w, err)
	}
}

func TestOperationsFor(t *testing.T) {
	cases := []struct {
		in, out []string
		want    []string
	}{
		{[]string{"text"}, []string{"image"}, []string{OpImage}},
		{[]string{"text", "image"}, []string{"image", "video"}, []string{OpImage, OpImageEdit, OpVideo}},
		{[]string{"text"}, []string{"text"}, []string{OpChat}},
		{[]string{"audio"}, []string{"text"}, []string{OpTranscribe}},
		{[]string{"text"}, []string{"audio", "embedding"}, []string{OpSpeech, OpEmbed}},
		{[]string{"text", "documents"}, []string{"score"}, []string{OpRerank}},
	}
	for _, c := range cases {
		if got := OperationsFor(c.in, c.out); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v->%v = %v want %v", c.in, c.out, got, c.want)
		}
	}
}

func TestSecretHeader(t *testing.T) {
	for _, h := range []string{"Authorization", "x-api-key", "X-Auth-Token", "Cookie", "cf-access-client-secret", "Proxy-Authorization"} {
		if !SecretHeader(h, "v") {
			t.Errorf("%s not secret", h)
		}
	}
	for _, h := range []string{"X-Engine-Mode", "Accept", "Prefer"} {
		if SecretHeader(h, "fast") {
			t.Errorf("%s secret", h)
		}
	}
}
