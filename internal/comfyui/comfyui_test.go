package comfyui_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/comfyui"
	"github.com/torvanis/janus/internal/comfyui/comfyuitest"
)

func starter(t *testing.T, key string) (comfyui.Starter, comfyui.Graph) {
	t.Helper()
	st, ok := comfyui.StarterByKey(key)
	if !ok {
		t.Fatalf("no starter %s", key)
	}
	g, err := comfyui.ParseGraph(st.Workflow)
	if err != nil {
		t.Fatal(err)
	}
	return st, g
}

func ip(v int) *int                                { return &v }
func fp(v float64) *float64                        { return &v }
func i64(v int64) *int64                           { return &v }
func sp(v string) *string                          { return &v }
func input(g comfyui.Graph, node, name string) any { return g[node].Inputs[name] }

// fakeInfo is the fake engine's /object_info.
func fakeInfo(t *testing.T) map[string]comfyui.NodeInfo {
	t.Helper()
	f := comfyuitest.New()
	defer f.Close()
	info, err := comfyui.Client{D: comfyui.HTTPDoer{BaseURL: f.URL}}.ObjectInfo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestParseGraphRefusesTheEditorFormat(t *testing.T) {
	_, err := comfyui.ParseGraph([]byte(`{"last_node_id":9,"nodes":[{"id":3,"type":"KSampler"}],"links":[]}`))
	if err == nil || !strings.Contains(err.Error(), "Export (API)") {
		t.Fatalf("editor format: err = %v, want a pointer to Export (API)", err)
	}
	if _, err := comfyui.ParseGraph([]byte(`{"3":{"inputs":{}}}`)); err == nil {
		t.Fatal("a node without class_type was accepted")
	}
	// A saved /prompt body is unwrapped.
	g, err := comfyui.ParseGraph([]byte(`{"prompt":{"1":{"class_type":"SaveImage","inputs":{}}},"client_id":"x"}`))
	if err != nil || g["1"] == nil {
		t.Fatalf("prompt body: %v", err)
	}
}

func TestFillImageAppliesDefaultsLimitsAndPrefix(t *testing.T) {
	st, g := starter(t, "sdxl-txt2img")
	out, res, err := comfyui.Fill(g, st.Config, comfyui.Inputs{Prompt: "a cat", Width: ip(1000), Height: ip(768), Batch: ip(3), Seed: i64(42), Steps: ip(30)}, "janus/abc")
	if err != nil {
		t.Fatal(err)
	}
	if input(out, "6", "text") != "a cat" || input(out, "7", "text") != st.Config.Defaults.NegativePrompt {
		t.Fatalf("prompts = %v / %v", input(out, "6", "text"), input(out, "7", "text"))
	}
	// 1000 is rounded down to a multiple of 8.
	if input(out, "5", "width") != 1000 || input(out, "5", "height") != 768 || input(out, "5", "batch_size") != 3 {
		t.Fatalf("latent = %v", out["5"].Inputs)
	}
	if input(out, "3", "seed") != int64(42) || input(out, "3", "steps") != 30 || res.Batch != 3 || !res.SeedSet {
		t.Fatalf("sampler = %v res = %+v", out["3"].Inputs, res)
	}
	if input(out, "9", "filename_prefix") != "janus/abc" {
		t.Fatalf("prefix = %v", input(out, "9", "filename_prefix"))
	}
	// The stored template is untouched.
	if input(g, "6", "text") == "a cat" {
		t.Fatal("Fill changed the template")
	}
	// Defaults when nothing is asked; a random seed each time.
	out1, r1, _ := comfyui.Fill(g, st.Config, comfyui.Inputs{Prompt: "x"}, "")
	_, r2, _ := comfyui.Fill(g, st.Config, comfyui.Inputs{Prompt: "x"}, "")
	if input(out1, "5", "width") != 1024 || input(out1, "3", "steps") != 25 || r1.Seed == r2.Seed {
		t.Fatalf("defaults: %v %v seeds %d %d", out1["5"].Inputs, out1["3"].Inputs, r1.Seed, r2.Seed)
	}
	if input(out1, "9", "filename_prefix") != "janus/ComfyUI" {
		t.Fatal("an empty prefix changed the output prefix")
	}

	for _, tc := range []struct {
		name  string
		in    comfyui.Inputs
		param string
	}{
		{"too wide", comfyui.Inputs{Prompt: "x", Width: ip(2048), Height: ip(1024)}, "size"},
		{"too many", comfyui.Inputs{Prompt: "x", Batch: ip(5)}, "n"},
		{"too many steps", comfyui.Inputs{Prompt: "x", Steps: ip(61)}, "steps"},
		{"no prompt", comfyui.Inputs{}, "prompt"},
		{"negative seed", comfyui.Inputs{Prompt: "x", Seed: i64(-1)}, "seed"},
		{"bad guidance", comfyui.Inputs{Prompt: "x", CFG: fp(500)}, "guidance_scale"},
		{"no image input", comfyui.Inputs{Prompt: "x", Image: "janus/a.png"}, "image"},
		{"length on an image", comfyui.Inputs{Prompt: "x", Frames: ip(10)}, "num_frames"},
	} {
		_, _, err := comfyui.Fill(g, st.Config, tc.in, "")
		var ie *comfyui.InputError
		if !errors.As(err, &ie) || ie.Param != tc.param {
			t.Errorf("%s: err = %v, want an input error on %s", tc.name, err, tc.param)
		}
	}
	// An explicit empty negative prompt clears the default.
	out2, _, _ := comfyui.Fill(g, st.Config, comfyui.Inputs{Prompt: "x", NegativePrompt: sp("")}, "")
	if input(out2, "7", "text") != "" {
		t.Fatalf("negative = %v", input(out2, "7", "text"))
	}
}

func TestFillVideoTurnsSecondsIntoFrames(t *testing.T) {
	st, g := starter(t, "wan22-5b-t2v")
	out, res, err := comfyui.Fill(g, st.Config, comfyui.Inputs{Prompt: "a fox"}, "")
	if err != nil {
		t.Fatal(err)
	}
	// Default 5 s at 24 fps: 120 frames, Wan's 4k+1 → 121; billed 5 s.
	if input(out, "55", "length") != 121 || res.Seconds != 5 || input(out, "57", "fps") != float64(24) {
		t.Fatalf("default: length %v fps %v res %+v", input(out, "55", "length"), input(out, "57", "fps"), res)
	}
	out, res, err = comfyui.Fill(g, st.Config, comfyui.Inputs{Prompt: "a fox", Seconds: fp(3), Width: ip(832), Height: ip(480)}, "")
	if err != nil {
		t.Fatal(err)
	}
	if input(out, "55", "length") != 73 || res.Seconds != 3 || res.Width != 832 || res.Height != 480 {
		t.Fatalf("3 s: length %v res %+v", input(out, "55", "length"), res)
	}
	if _, _, err := comfyui.Fill(g, st.Config, comfyui.Inputs{Prompt: "a fox", Seconds: fp(8)}, ""); err == nil || !strings.Contains(err.Error(), "at most 5 seconds") {
		t.Fatalf("8 s: err = %v", err)
	}
	if _, _, err := comfyui.Fill(g, st.Config, comfyui.Inputs{Prompt: "a fox", Frames: ip(200)}, ""); err == nil {
		t.Fatal("200 frames accepted over max_frames 121")
	}
	// 832 is a multiple of 32; 840 is rounded down.
	out, _, _ = comfyui.Fill(g, st.Config, comfyui.Inputs{Prompt: "a fox", Width: ip(840), Height: ip(480)}, "")
	if input(out, "55", "width") != 832 {
		t.Fatalf("width = %v", input(out, "55", "width"))
	}
}

func TestValidateStartersPassOnTheEngine(t *testing.T) {
	info := fakeInfo(t)
	for _, st := range comfyui.Starters() {
		g, err := comfyui.ParseGraph(st.Workflow)
		if err != nil {
			t.Fatal(err)
		}
		r := comfyui.Validate(g, st.Modality, st.Config, info, false)
		if !r.OK() || !r.Checked {
			t.Errorf("%s: %+v", st.Key, r)
		}
		// The suggestion for the starter's own workflow finds the same
		// prompt, output and size inputs.
		s := comfyui.Suggest(g)
		if s.Modality != st.Modality || s.Config.Params["prompt"][0] != st.Config.Params["prompt"][0] ||
			s.Config.Params["negative_prompt"][0] != st.Config.Params["negative_prompt"][0] ||
			s.Config.Outputs[0] != st.Config.Outputs[0] || s.Config.Params["width"][0] != st.Config.Params["width"][0] ||
			s.Config.Params["seed"][0] != st.Config.Params["seed"][0] || s.Config.Params["steps"][0] != st.Config.Params["steps"][0] {
			t.Errorf("%s: suggestion %+v, want the starter's mapping %+v", st.Key, s.Config, st.Config)
		}
	}
	_, wan := starter(t, "wan22-5b-t2v")
	s := comfyui.Suggest(wan)
	if s.Config.Params["frames"][0] != "55.inputs.length" || s.Config.Params["fps"][0] != "57.inputs.fps" || s.Config.Limits.FrameStep != 4 || s.Config.Defaults.FPS != 24 {
		t.Fatalf("wan suggestion = %+v", s.Config)
	}
}

func TestValidateDenyListAndMapping(t *testing.T) {
	info := fakeInfo(t)
	st, g := starter(t, "sdxl-txt2img")
	g["20"] = &comfyui.Node{ClassType: "Load Text File", Inputs: map[string]any{"file_path": "/etc/passwd"}}
	r := comfyui.Validate(g, "image", st.Config, info, false)
	if r.OK() || len(r.Denied) != 1 || r.Denied[0] != "Load Text File" || !strings.Contains(r.Errors[0].Message, "reads any file") {
		t.Fatalf("deny list: %+v", r)
	}
	r = comfyui.Validate(g, "image", st.Config, info, true)
	if !r.OK() || len(r.Warnings) == 0 || !strings.Contains(r.Warnings[0].Message, "Allow unsafe nodes") {
		t.Fatalf("override: %+v", r)
	}
	// A code-running node the list does not name is caught by its name.
	for _, class := range []string{"ExecutePythonCode", "RunShellCommand|custom", "Evaluate Integers"} {
		if comfyui.DeniedReason(class) == "" {
			t.Errorf("%s is not denied", class)
		}
	}
	for _, class := range []string{"KSampler", "ExecutionBlocker", "SaveImage", "LoadImage", "CLIPTextEncode", "PrimitiveString"} {
		if why := comfyui.DeniedReason(class); why != "" {
			t.Errorf("core node %s is denied: %s", class, why)
		}
	}

	// Mapping mistakes.
	_, g = starter(t, "sdxl-txt2img")
	bad := st.Config
	bad.Params = map[string][]string{"prompt": {"6.inputs.clip"}, "steps": {"99.inputs.steps"}, "colour": {"3.inputs.cfg"}, "seed": {"3.inputs.nope"}}
	bad.Outputs = []string{"8"}
	r = comfyui.Validate(g, "image", bad, info, false)
	msgs := []string{}
	for _, e := range r.Errors {
		msgs = append(msgs, e.Field+": "+e.Message)
	}
	all := strings.Join(msgs, "\n")
	for _, want := range []string{"params.prompt: 6.inputs.clip: that input is wired", "params.steps: 99.inputs.steps: the workflow has no node 99",
		"params.colour: colour is not a parameter", `params.seed: 3.inputs.nope: node 3 (KSampler) has no input "nope"`, "outputs: Node 8 (VAEDecode) is not an output node"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
	// A class the engine lacks.
	_, g = starter(t, "sdxl-txt2img")
	g["4"].ClassType = "CheckpointLoaderMissing"
	if r := comfyui.Validate(g, "image", st.Config, info, false); r.OK() || !strings.Contains(r.Errors[0].Message, "does not have") {
		t.Fatalf("missing class: %+v", r)
	}
	// Engine unreachable: saved with a warning.
	if r := comfyui.Validate(g, "image", st.Config, nil, false); !r.OK() || r.Checked || len(r.Warnings) == 0 {
		t.Fatalf("offline: %+v", r)
	}
}

func TestHistoryFilesByModality(t *testing.T) {
	raw := `{"outputs":{
		"9":{"images":[{"filename":"a_00001_.png","subfolder":"janus","type":"output"},{"filename":"../x.png","subfolder":"","type":"output"}]},
		"58":{"images":[{"filename":"v_00001_.mp4","subfolder":"janus","type":"output"}],"animated":[true]},
		"70":{"gifs":[{"filename":"c_00001.mp4","subfolder":"","type":"output","format":"video/h264-mp4","frame_rate":16,"fullpath":"/x"}]},
		"80":{"audio":[{"filename":"s_00001_.flac","subfolder":"audio","type":"output"}]}},
		"status":{"status_str":"success","completed":true,"messages":[["execution_start",{"prompt_id":"p","timestamp":1000}],["execution_success",{"prompt_id":"p","timestamp":4500}]]}}`
	var h comfyui.HistoryEntry
	if err := json.Unmarshal([]byte(raw), &h); err != nil {
		t.Fatal(err)
	}
	if f := h.Files([]string{"9", "58"}, "image"); len(f) != 1 || f[0].Filename != "a_00001_.png" {
		t.Fatalf("images = %+v", f)
	}
	if f := h.Files([]string{"58", "70"}, "video"); len(f) != 2 || f[1].FrameRate != 16 {
		t.Fatalf("videos = %+v", f)
	}
	if f := h.Files([]string{"80"}, "audio"); len(f) != 1 || f[0].Subfolder != "audio" {
		t.Fatalf("audio = %+v", f)
	}
	if !h.Succeeded() || h.EngineTime().Milliseconds() != 3500 {
		t.Fatalf("succeeded %v engine %v", h.Succeeded(), h.EngineTime())
	}
	var failed comfyui.HistoryEntry
	_ = json.Unmarshal([]byte(`{"outputs":{},"status":{"status_str":"error","completed":false,"messages":[["execution_error",{"node_type":"KSampler","exception_message":"CUDA out of memory","traceback":["secret"]}]]}}`), &failed)
	if failed.Succeeded() || failed.Failure() != "ComfyUI failed in node KSampler: CUDA out of memory" {
		t.Fatalf("failure = %q", failed.Failure())
	}
}

func TestClientAgainstTheFakeEngine(t *testing.T) {
	f := comfyuitest.New()
	defer f.Close()
	f.Bearer = "proxy-key"
	ctx := context.Background()
	h := http.Header{}
	h.Set("Authorization", "Bearer proxy-key")
	cl := comfyui.Client{D: comfyui.HTTPDoer{BaseURL: f.URL + "/", Header: h}}
	if _, err := (comfyui.Client{D: comfyui.HTTPDoer{BaseURL: f.URL}}).SystemStats(ctx); err == nil {
		t.Fatal("no credential: the authenticating proxy let it through")
	}
	stats, err := cl.SystemStats(ctx)
	if err != nil || stats.System.Version != "0.23.0" || len(stats.Devices) != 1 {
		t.Fatalf("stats: %+v %v", stats, err)
	}

	// Upload an input image; LoadImage takes "janus/<name>".
	name, err := cl.UploadImage(ctx, "janus_in.png", comfyuitest.PNG(1))
	if err != nil || name != "janus/janus_in.png" {
		t.Fatalf("upload = %q %v", name, err)
	}
	// A graph using an image that was never uploaded is refused with the
	// node's error.
	bad := comfyui.Graph{"1": {ClassType: "LoadImage", Inputs: map[string]any{"image": "janus/nope.png"}}, "2": {ClassType: "SaveImage", Inputs: map[string]any{"filename_prefix": "janus/x", "images": []any{"1", 0}}}}
	err = cl.Submit(ctx, bad, "p0", "janus")
	var se *comfyui.SubmitError
	if !errors.As(err, &se) || !strings.Contains(se.Message, "node 1 LoadImage: Value not in list") {
		t.Fatalf("bad image: %v", err)
	}
	unknown := comfyui.Graph{"1": {ClassType: "NoSuchNode", Inputs: map[string]any{}}}
	if err := cl.Submit(ctx, unknown, "p00", "janus"); !errors.As(err, &se) || !strings.Contains(se.Message, "does not exist") {
		t.Fatalf("unknown class: %v", err)
	}

	// Held: queued/running, then cancelled.
	f.Set(func(s *comfyuitest.Server) { s.Hold = true })
	good := comfyui.Graph{"1": {ClassType: "LoadImage", Inputs: map[string]any{"image": name}}, "2": {ClassType: "SaveImage", Inputs: map[string]any{"filename_prefix": "janus/abc", "images": []any{"1", 0}}}}
	for _, id := range []string{"p1", "p2"} {
		if err := cl.Submit(ctx, good, id, "janus"); err != nil {
			t.Fatal(err)
		}
	}
	q, err := cl.Queue(ctx)
	if err != nil || len(q.Running) != 1 || q.Running[0] != "p1" || len(q.Pending) != 1 || q.Pending[0] != "p2" {
		t.Fatalf("queue = %+v %v", q, err)
	}
	if _, found, _ := cl.History(ctx, "p1"); found {
		t.Fatal("history names a running prompt")
	}
	// Cancelling the waiting one does not stop the running one.
	if err := cl.Cancel(ctx, "p2"); err != nil {
		t.Fatal(err)
	}
	q, _ = cl.Queue(ctx)
	if len(q.Running) != 1 || len(q.Pending) != 0 {
		t.Fatalf("after cancelling p2: %+v", q)
	}
	f.Release()
	h1, found, err := cl.History(ctx, "p1")
	if err != nil || !found || !h1.Succeeded() {
		t.Fatalf("p1 history: %v %v", found, err)
	}
	files := h1.Files([]string{"2"}, "image")
	if len(files) != 1 || files[0].Subfolder != "janus" || !strings.HasPrefix(files[0].Filename, "abc_") {
		t.Fatalf("files = %+v", files)
	}
	resp, err := cl.View(ctx, files[0])
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.Header.Get("Content-Type") != "image/png" || len(data) < 50 {
		t.Fatalf("view: %q %d bytes", resp.Header.Get("Content-Type"), len(data))
	}
	// Forgetting the prompt drops its history; the file stays on disk
	// (ComfyUI has no delete for outputs).
	if err := cl.Forget(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := cl.History(ctx, "p1"); found {
		t.Fatal("forgotten prompt still in history")
	}
	if !f.HasFile(files[0].Filename) {
		t.Fatal("the fake deleted an output file; real ComfyUI cannot")
	}
}
