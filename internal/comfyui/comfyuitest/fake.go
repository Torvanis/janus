// Package comfyuitest is a fake ComfyUI server for tests. It speaks the
// routes Janus uses with ComfyUI's real shapes (server.py, v0.23.0) and
// reproduces its traps: /history answers {} until a prompt finished, queue
// items are positional arrays, an unknown node class or a LoadImage value
// that was never uploaded is refused with node_errors, /interrupt with a
// prompt_id only stops that prompt when it is the running one, and output
// files stay readable through /view after their history entry is deleted.
package comfyuitest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"time"
)

// PNG returns a real 8×8 PNG; variant changes its colour so images differ.
func PNG(variant byte) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for x := 0; x < 8; x++ {
		for y := 0; y < 8; y++ {
			img.Set(x, y, color.RGBA{R: variant, G: 120, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// MP4 sniffs as video/mp4.
var MP4 = append([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'}, make([]byte, 1500)...)

// FLAC is a FLAC stream header.
var FLAC = append([]byte("fLaC"), make([]byte, 200)...)

// Classes the fake knows, with their inputs and whether they save files.
var Classes = map[string]struct {
	Inputs []string
	Output bool
}{
	"CheckpointLoaderSimple":  {[]string{"ckpt_name"}, false},
	"CLIPTextEncode":          {[]string{"text", "clip"}, false},
	"EmptyLatentImage":        {[]string{"width", "height", "batch_size"}, false},
	"KSampler":                {[]string{"seed", "steps", "cfg", "sampler_name", "scheduler", "denoise", "model", "positive", "negative", "latent_image"}, false},
	"VAEDecode":               {[]string{"samples", "vae"}, false},
	"VAEEncode":               {[]string{"pixels", "vae"}, false},
	"SaveImage":               {[]string{"filename_prefix", "images"}, true},
	"PreviewImage":            {[]string{"images"}, true},
	"LoadImage":               {[]string{"image", "upload"}, false},
	"UNETLoader":              {[]string{"unet_name", "weight_dtype"}, false},
	"CLIPLoader":              {[]string{"clip_name", "type", "device"}, false},
	"VAELoader":               {[]string{"vae_name"}, false},
	"ModelSamplingSD3":        {[]string{"shift", "model"}, false},
	"Wan22ImageToVideoLatent": {[]string{"vae", "width", "height", "length", "batch_size", "start_image"}, false},
	"CreateVideo":             {[]string{"images", "fps", "audio"}, false},
	"SaveVideo":               {[]string{"video", "filename_prefix", "format", "codec"}, true},
	"VHS_VideoCombine":        {[]string{"images", "frame_rate", "loop_count", "filename_prefix", "format", "save_output"}, true},
	"EmptyAceStepLatentAudio": {[]string{"seconds", "batch_size"}, false},
	"SaveAudio":               {[]string{"audio", "filename_prefix"}, true},
	"Load Text File":          {[]string{"file_path"}, false},
}

type prompt struct {
	id      string
	graph   map[string]map[string]any
	started time.Time
	queued  time.Time
}

// Server is the fake. Zero knobs finish every prompt as soon as it runs.
type Server struct {
	*httptest.Server

	mu sync.Mutex
	// RunFor is how long a prompt runs once it starts.
	RunFor time.Duration
	// Hold keeps prompts running until Release.
	Hold bool
	// FailWith makes every prompt fail with this exception message.
	FailWith string
	// Bearer, when set, refuses requests without "Authorization: Bearer <it>"
	// (an authenticating proxy in front of ComfyUI).
	Bearer string
	// Down makes every route answer 502.
	Down bool

	pending    []*prompt
	running    *prompt
	history    map[string]map[string]any
	files      map[string][]byte // "type/subfolder/filename"
	counter    int
	variant    byte
	Prompts    []map[string]map[string]any // every accepted graph
	Uploads    []string
	Views      []string
	Deleted    []string // POST /queue delete ids
	Stopped    []string // ids /interrupt stopped
	Forgot     []string // POST /history delete ids
	Calls      []string // "METHOD path"
	Interrupts int
}

// New starts a fake.
func New() *Server {
	s := &Server{history: map[string]map[string]any{}, files: map[string][]byte{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Release lets held prompts finish.
func (s *Server) Release() {
	s.mu.Lock()
	s.Hold = false
	s.mu.Unlock()
}

// Set changes knobs under the lock.
func (s *Server) Set(f func(s *Server)) {
	s.mu.Lock()
	f(s)
	s.mu.Unlock()
}

// Snapshot runs f under the lock (for reading counters).
func (s *Server) Snapshot(f func(s *Server)) {
	s.mu.Lock()
	f(s)
	s.mu.Unlock()
}

// HasFile reports whether an output file still exists on the "disk".
func (s *Server) HasFile(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.files {
		if strings.HasSuffix(k, "/"+name) {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Calls = append(s.Calls, r.Method+" "+r.URL.Path)
	if s.Down {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	if s.Bearer != "" && r.Header.Get("Authorization") != "Bearer "+s.Bearer {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.advance()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/system_stats":
		writeJSON(w, 200, map[string]any{
			"system":  map[string]any{"os": "linux", "comfyui_version": "0.23.0", "python_version": "3.12", "pytorch_version": "2.8.0", "ram_total": 64 << 30, "ram_free": 32 << 30, "argv": []string{"main.py"}},
			"devices": []any{map[string]any{"name": "cuda:0 Fake GPU", "type": "cuda", "index": 0, "vram_total": 24 << 30, "vram_free": 20 << 30}},
		})
	case r.Method == http.MethodGet && r.URL.Path == "/object_info":
		out := map[string]any{}
		for name, c := range Classes {
			req := map[string]any{}
			for _, in := range c.Inputs {
				req[in] = []any{"*", map[string]any{}}
			}
			out[name] = map[string]any{"input": map[string]any{"required": req}, "output_node": c.Output, "name": name, "category": "fake", "python_module": "nodes"}
		}
		writeJSON(w, 200, out)
	case r.Method == http.MethodPost && r.URL.Path == "/prompt":
		s.submit(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/history/"):
		id := strings.TrimPrefix(r.URL.Path, "/history/")
		if h, ok := s.history[id]; ok {
			writeJSON(w, 200, map[string]any{id: h})
			return
		}
		writeJSON(w, 200, map[string]any{})
	case r.Method == http.MethodGet && r.URL.Path == "/queue":
		item := func(p *prompt, n int) []any {
			return []any{n, p.id, p.graph, map[string]any{"client_id": "x"}, []string{}}
		}
		running, pending := []any{}, []any{}
		if s.running != nil {
			running = append(running, item(s.running, 0))
		}
		for i, p := range s.pending {
			pending = append(pending, item(p, i+1))
		}
		writeJSON(w, 200, map[string]any{"queue_running": running, "queue_pending": pending})
	case r.Method == http.MethodPost && r.URL.Path == "/queue":
		var body struct {
			Delete []string `json:"delete"`
			Clear  bool     `json:"clear"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, id := range body.Delete {
			s.Deleted = append(s.Deleted, id)
			kept := s.pending[:0]
			for _, p := range s.pending {
				if p.id != id {
					kept = append(kept, p)
				}
			}
			s.pending = kept
		}
		w.WriteHeader(200)
	case r.Method == http.MethodPost && r.URL.Path == "/interrupt":
		var body struct {
			PromptID string `json:"prompt_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.Interrupts++
		if s.running != nil && (body.PromptID == "" || body.PromptID == s.running.id) {
			s.Stopped = append(s.Stopped, s.running.id)
			s.finish(s.running, "interrupted")
			s.running = nil
			s.advance()
		}
		w.WriteHeader(200)
	case r.Method == http.MethodPost && r.URL.Path == "/history":
		var body struct {
			Delete []string `json:"delete"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, id := range body.Delete {
			s.Forgot = append(s.Forgot, id)
			delete(s.history, id)
		}
		w.WriteHeader(200)
	case r.Method == http.MethodGet && r.URL.Path == "/view":
		q := r.URL.Query()
		name := q.Get("filename")
		if name == "" || name[0] == '/' || strings.Contains(name, "..") {
			w.WriteHeader(400)
			return
		}
		t := q.Get("type")
		if t == "" {
			t = "output"
		}
		key := t + "/" + q.Get("subfolder") + "/" + path.Base(name)
		data, ok := s.files[key]
		if !ok {
			w.WriteHeader(404)
			return
		}
		s.Views = append(s.Views, key)
		ct := map[string]string{".png": "image/png", ".mp4": "video/mp4", ".flac": "audio/flac"}[path.Ext(name)]
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Disposition", `filename="`+name+`"`)
		_, _ = w.Write(data)
	case r.Method == http.MethodPost && r.URL.Path == "/upload/image":
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			w.WriteHeader(400)
			return
		}
		f, hdr, err := r.FormFile("image")
		if err != nil || hdr.Filename == "" {
			w.WriteHeader(400)
			return
		}
		data, _ := io.ReadAll(f)
		t := r.FormValue("type")
		if t == "" {
			t = "input"
		}
		sub := r.FormValue("subfolder")
		s.files[t+"/"+sub+"/"+hdr.Filename] = data
		s.Uploads = append(s.Uploads, sub+"/"+hdr.Filename)
		writeJSON(w, 200, map[string]any{"name": hdr.Filename, "subfolder": sub, "type": t})
	default:
		w.WriteHeader(404)
	}
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Prompt   map[string]map[string]any `json:"prompt"`
		PromptID string                    `json:"prompt_id"`
		ClientID string                    `json:"client_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Prompt == nil {
		writeJSON(w, 400, map[string]any{"error": map[string]any{"type": "no_prompt", "message": "No prompt provided", "details": "No prompt provided", "extra_info": map[string]any{}}, "node_errors": map[string]any{}})
		return
	}
	nodeErrors := map[string]any{}
	for id, n := range body.Prompt {
		class, _ := n["class_type"].(string)
		if _, ok := Classes[class]; !ok {
			writeJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_prompt", "message": "Cannot execute because node " + class + " does not exist.", "details": "Node ID '#" + id + "'", "extra_info": map[string]any{}}, "node_errors": map[string]any{}})
			return
		}
		if class == "LoadImage" {
			inputs, _ := n["inputs"].(map[string]any)
			img, _ := inputs["image"].(string)
			if _, ok := s.files["input/"+path.Dir(img)+"/"+path.Base(img)]; !ok {
				if _, ok2 := s.files["input//"+img]; !ok2 {
					nodeErrors[id] = map[string]any{"class_type": class, "dependent_outputs": []string{}, "errors": []any{map[string]any{
						"type": "value_not_in_list", "message": "Value not in list", "details": fmt.Sprintf("image: '%s' not in []", img), "extra_info": map[string]any{}}}}
				}
			}
		}
	}
	if len(nodeErrors) > 0 {
		writeJSON(w, 400, map[string]any{"error": map[string]any{"type": "prompt_outputs_failed_validation", "message": "Prompt outputs failed validation", "details": "", "extra_info": map[string]any{}}, "node_errors": nodeErrors})
		return
	}
	id := body.PromptID
	if id == "" {
		s.counter++
		id = fmt.Sprintf("fake-%d", s.counter)
	}
	s.Prompts = append(s.Prompts, body.Prompt)
	s.pending = append(s.pending, &prompt{id: id, graph: body.Prompt, queued: time.Now()})
	s.advance()
	writeJSON(w, 200, map[string]any{"prompt_id": id, "number": len(s.Prompts), "node_errors": map[string]any{}})
}

// advance moves the queue on: the first pending prompt runs; a running
// prompt finishes after RunFor unless held.
func (s *Server) advance() {
	for {
		if s.running == nil {
			if len(s.pending) == 0 {
				return
			}
			s.running = s.pending[0]
			s.pending = s.pending[1:]
			s.running.started = time.Now()
		}
		if s.Hold || time.Since(s.running.started) < s.RunFor {
			return
		}
		if s.FailWith != "" {
			s.finish(s.running, "error")
		} else {
			s.finish(s.running, "success")
		}
		s.running = nil
	}
}

func (s *Server) finish(p *prompt, how string) {
	start := p.started.UnixMilli()
	end := time.Now().UnixMilli()
	msgs := []any{[]any{"execution_start", map[string]any{"prompt_id": p.id, "timestamp": start}}}
	outputs := map[string]any{}
	status := "success"
	switch how {
	case "interrupted":
		status = "error"
		msgs = append(msgs, []any{"execution_interrupted", map[string]any{"prompt_id": p.id, "node_id": "3", "node_type": "KSampler", "executed": []string{}, "timestamp": end}})
	case "error":
		status = "error"
		msgs = append(msgs, []any{"execution_error", map[string]any{"prompt_id": p.id, "node_id": "3", "node_type": "KSampler",
			"exception_message": s.FailWith, "exception_type": "torch.OutOfMemoryError", "traceback": []string{"File x.py"}, "timestamp": end}})
	default:
		msgs = append(msgs, []any{"execution_success", map[string]any{"prompt_id": p.id, "timestamp": end + 1500}})
		outputs = s.makeOutputs(p)
	}
	s.history[p.id] = map[string]any{
		"prompt":  []any{0, p.id, p.graph, map[string]any{}, []string{}},
		"outputs": outputs,
		"status":  map[string]any{"status_str": status, "completed": status == "success", "messages": msgs},
		"meta":    map[string]any{},
	}
}

func (s *Server) makeOutputs(p *prompt) map[string]any {
	batch := 1
	for _, n := range p.graph {
		if in, ok := n["inputs"].(map[string]any); ok {
			if b, ok := in["batch_size"].(float64); ok && b > 1 {
				batch = int(b)
			}
		}
	}
	out := map[string]any{}
	for id, n := range p.graph {
		class, _ := n["class_type"].(string)
		inputs, _ := n["inputs"].(map[string]any)
		prefix, _ := inputs["filename_prefix"].(string)
		if prefix == "" {
			prefix = "ComfyUI"
		}
		sub, base := path.Split(prefix)
		sub = strings.TrimSuffix(sub, "/")
		save := func(ext string, data []byte, i int) map[string]any {
			s.counter++
			name := fmt.Sprintf("%s_%05d_.%s", base, s.counter, ext)
			s.files["output/"+sub+"/"+name] = data
			return map[string]any{"filename": name, "subfolder": sub, "type": "output"}
		}
		switch class {
		case "SaveImage":
			var items []any
			for i := 0; i < batch; i++ {
				s.variant++
				items = append(items, save("png", PNG(s.variant), i))
			}
			out[id] = map[string]any{"images": items}
		case "SaveVideo":
			out[id] = map[string]any{"images": []any{save("mp4", MP4, 0)}, "animated": []bool{true}}
		case "VHS_VideoCombine":
			item := save("mp4", MP4, 0)
			item["format"] = "video/h264-mp4"
			item["frame_rate"] = inputs["frame_rate"]
			item["fullpath"] = "/opt/ComfyUI/output/" + item["filename"].(string)
			out[id] = map[string]any{"gifs": []any{item}}
		case "SaveAudio":
			out[id] = map[string]any{"audio": []any{save("flac", FLAC, 0)}}
		}
	}
	return out
}
