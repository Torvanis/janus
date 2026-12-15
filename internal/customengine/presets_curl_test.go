package customengine

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestPresetsValid(t *testing.T) {
	ps := Presets()
	want := []string{"openai_images", "openai_videos", "diffusers_example_server", "diffusers_server_async",
		"hf_inference_endpoint_image", "hf_inference_endpoint_video", "replicate_style", "fal_style",
		"openai_speech", "openai_transcriptions", "openai_embeddings", "tei_embeddings", "tei_rerank", "whisper_asr_webservice",
		"openai_chat", "tgi_generate", "ollama_generate", "koboldcpp", "blank"}
	var ids []string
	for _, p := range ps {
		ids = append(ids, p.ID)
		if p.Label == "" || p.Description == "" {
			t.Errorf("%s: label/description missing", p.ID)
		}
		w, err := Validate(p.Template)
		if err != nil {
			t.Errorf("%s: %v", p.ID, err)
		}
		t.Logf("%s warnings: %v", p.ID, w)
		// Round-trips through JSON and still validates.
		b, _ := json.Marshal(p.Template)
		again, err := Parse(b)
		if err != nil {
			t.Fatalf("%s: reparse: %v", p.ID, err)
		}
		if _, err := Validate(again); err != nil {
			t.Errorf("%s reparsed: %v", p.ID, err)
		}
		// Every supported section renders with plain values.
		for op, s := range p.Template.Operations {
			vals := map[string]any{"prompt": "a red fox in snow", "model": "m", "size": "512x512", "n": 1, "seconds": 2,
				"image": File{Data: []byte("x"), ContentType: "image/png"},
				"input": "hello", "file": &File{Data: []byte("RIFF"), ContentType: "audio/wav"},
				"query": "red fruit", "documents": []string{"apple", "banana"},
				"messages": []any{map[string]any{"role": "user", "content": "hi"}}, "prompt_text": "User: hi\nAssistant:"}
			if _, err := Render(s, vals); err != nil {
				t.Errorf("%s/%s render: %v", p.ID, op, err)
			}
		}
	}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("preset ids %v", ids)
	}
	// Copies are independent.
	ps[0].Template.Operations[OpImage].Request.Path = "/changed"
	if Presets()[0].Template.Operations[OpImage].Request.Path == "/changed" {
		t.Fatal("presets share state")
	}
}

func TestShellSplit(t *testing.T) {
	got, err := shellSplit("curl -H 'A: b c' \"x\\\"y\" a\\ b $'l\\n2' \\\n  --json '{}'")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"curl", "-H", "A: b c", `x"y`, "a b", "l\n2", "--json", "{}"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%q", got)
	}
	for _, bad := range []string{"curl 'x", `curl "x`, "curl $'x"} {
		if _, err := shellSplit(bad); err == nil {
			t.Errorf("%q split", bad)
		}
	}
}

func TestImportCurlJSON(t *testing.T) {
	cmd := `curl -sS -X POST "https://engine.example.com:8443/api/v1/generate?mode=fast&api_key=zzz" \
	  -H "Authorization: Bearer sk-123" \
	  -H 'Content-Type: application/json' \
	  -H "X-Engine-Mode: quality" \
	  -H "x-api-key: abc" \
	  -d '{"input":{"prompt":"A cinematic shot of a lighthouse at dusk","negative_prompt":"blurry, low quality image",
	       "width":832,"height":480,"num_frames":81,"fps":16,"seed":42,"num_inference_steps":30,"guidance_scale":5.0,
	       "resolution":"832x480","sampler":"euler"}}'`
	sec, guesses, warnings, err := ImportCurl(cmd, OpVideo)
	if err != nil {
		t.Fatal(err)
	}
	rq := sec.Request
	if rq.Method != "POST" || rq.Path != "/api/v1/generate?mode=fast" || rq.ContentType != ContentJSON {
		t.Fatalf("request %+v", rq)
	}
	if !reflect.DeepEqual(rq.Headers, map[string]string{"X-Engine-Mode": "quality"}) {
		t.Fatalf("headers %v", rq.Headers)
	}
	in := rq.Body.(map[string]any)["input"].(map[string]any)
	wantBody := map[string]any{"prompt": "{{prompt}}", "negative_prompt": "{{negative_prompt}}", "width": "{{width}}",
		"height": "{{height}}", "num_frames": "{{frames}}", "fps": "{{fps}}", "seed": "{{seed}}", "num_inference_steps": "{{steps}}",
		"guidance_scale": "{{guidance}}", "resolution": "{{size}}", "sampler": "euler"}
	if !reflect.DeepEqual(in, wantBody) {
		t.Fatalf("body %v", in)
	}
	if len(guesses) != 10 {
		t.Fatalf("guesses %d: %+v", len(guesses), guesses)
	}
	all := strings.Join(warnings, "\n")
	for _, w := range []string{"Authorization " + keptOut, "x-api-key " + keptOut, "api_key " + keptOut, "https://engine.example.com:8443"} {
		if !strings.Contains(all, w) {
			t.Errorf("warning %q missing in:\n%s", w, all)
		}
	}
	// The result validates once wrapped in a template.
	tpl := &Template{Modalities: Modalities{In: []string{"text"}, Out: []string{"video"}}, Operations: map[string]*Section{OpVideo: &sec}}
	if _, err := Validate(tpl); err != nil {
		t.Fatalf("imported section invalid: %v", err)
	}
}

func TestImportCurlVariants(t *testing.T) {
	// --json implies POST; image op does not guess frames.
	sec, guesses, _, err := ImportCurl(`curl https://h/v1/img --json '{"prompt":"a small house by the lake","num_frames":9,"size":"1024x1024"}'`, OpImage)
	if err != nil {
		t.Fatal(err)
	}
	b := sec.Request.Body.(map[string]any)
	if sec.Request.Method != "POST" || b["prompt"] != "{{prompt}}" || b["size"] != "{{size}}" || b["num_frames"] != json.Number("9") || len(guesses) != 2 {
		t.Fatalf("%+v %v", sec.Request, guesses)
	}
	// -F multipart with an image file and attached -XPUT.
	sec, guesses, _, err = ImportCurl(`curl -XPUT http://h/edit -F "prompt=make the sky purple and stormy" -F image=@cat.png -F steps=20 -F other=@x.bin`, OpImageEdit)
	if err != nil {
		t.Fatal(err)
	}
	if sec.Request.Method != "PUT" || sec.Request.ContentType != ContentMultipart ||
		sec.Request.Files[PhImage] != (FileSpec{Field: "image", As: FilePart}) {
		t.Fatalf("%+v", sec.Request)
	}
	b = sec.Request.Body.(map[string]any)
	if b["prompt"] != "{{prompt}}" || b["steps"] != "{{steps}}" || len(guesses) != 3 {
		t.Fatalf("%v %v", b, guesses)
	}
	// Form data.
	sec, _, _, err = ImportCurl(`curl http://h/gen -d 'prompt=a+dog+on+a+bike+today&width=512' -u me:pw`, OpImage)
	if err != nil {
		t.Fatal(err)
	}
	b = sec.Request.Body.(map[string]any)
	if sec.Request.ContentType != ContentForm || b["prompt"] != "{{prompt}}" || b["width"] != "{{width}}" {
		t.Fatalf("%+v", sec.Request)
	}
	// No data: GET.
	sec, _, warnings, err := ImportCurl(`curl --url https://h`, OpImage)
	if err != nil || sec.Request.Method != "GET" || sec.Request.Path != "/" || !strings.Contains(strings.Join(warnings, "|"), "no prompt") {
		t.Fatal(sec.Request, warnings, err)
	}
	// Errors.
	for name, c := range map[string][2]string{
		"no url":     {`curl -d '{}'`, OpImage},
		"bad op":     {`curl https://h`, "bogus"},
		"bad json":   {`curl https://h --json '{bad'`, OpImage},
		"no value":   {`curl https://h -H`, OpImage},
		"unbalanced": {`curl 'https://h`, OpImage},
	} {
		if _, _, _, err := ImportCurl(c[0], c[1]); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
