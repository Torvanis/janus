// Package comfyui runs administrator-made ComfyUI workflow templates.
//
// ComfyUI (https://github.com/comfyanonymous/ComfyUI) has no fixed request
// schema: every job is a node graph in "API format" (the JSON the ComfyUI
// editor writes with Export (API)). Janus never lets a caller send a graph.
// An administrator saves a workflow as a template, maps the request fields
// Janus understands (prompt, size, seed, steps, frames, an input image, …)
// onto node inputs, and the template becomes an ordinary Janus model: grants,
// pricing, routing, rules, quotas and safety checks apply to it like to any
// other model.
//
// This package holds everything ComfyUI-specific that does not need the
// database: the template configuration and how a request fills it in
// (template.go), saving-time checks including the node deny list
// (validate.go), mapping suggestions for the editor (suggest.go), the HTTP
// client for ComfyUI's routes (client.go), reading /history (history.go) and
// the built-in example templates (starters.go).
//
// Routes used (ComfyUI server.py, verified against v0.23.0):
//
//	POST /prompt                {"prompt": graph, "prompt_id": id, "client_id": c} → {"prompt_id","number","node_errors"}; 400 {"error","node_errors"}
//	GET  /history/{prompt_id}   {} until the prompt finished, then {id: {"prompt","outputs","status","meta"}}
//	GET  /queue                 {"queue_running": [[number, prompt_id, …]], "queue_pending": [...]}
//	POST /queue                 {"delete": [prompt_id]} removes a pending prompt
//	POST /interrupt             {"prompt_id": id} stops it only when it is the running one
//	POST /history               {"delete": [prompt_id]} forgets a finished prompt (output FILES stay on disk)
//	GET  /view?filename=&subfolder=&type=output   the file bytes
//	POST /upload/image          multipart image (+ type, subfolder, overwrite) → {"name","subfolder","type"}
//	GET  /object_info           every node class with its inputs and whether it is an output node
//	GET  /system_stats          version, RAM, devices (VRAM) — the health check
package comfyui

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
)

// Modalities a template can produce.
const (
	ModalityImage = "image"
	ModalityVideo = "video"
	ModalityAudio = "audio"
)

// Parameter names a template can map. They are what a request can set.
const (
	ParamPrompt         = "prompt"
	ParamNegativePrompt = "negative_prompt"
	ParamWidth          = "width"
	ParamHeight         = "height"
	ParamBatch          = "batch"
	ParamSeed           = "seed"
	ParamSteps          = "steps"
	ParamCFG            = "cfg"
	ParamDenoise        = "denoise"
	ParamFrames         = "frames"
	ParamFPS            = "fps"
	ParamSeconds        = "seconds"
	ParamImage          = "image"
)

// Params lists every mappable parameter in editor order.
var Params = []string{ParamPrompt, ParamNegativePrompt, ParamWidth, ParamHeight, ParamBatch, ParamSeed, ParamSteps,
	ParamCFG, ParamDenoise, ParamFrames, ParamFPS, ParamSeconds, ParamImage}

// paramKind is the JSON type a parameter writes into the graph.
var paramKind = map[string]string{
	ParamPrompt: "string", ParamNegativePrompt: "string", ParamImage: "string",
	ParamWidth: "int", ParamHeight: "int", ParamBatch: "int", ParamSeed: "int", ParamSteps: "int", ParamFrames: "int",
	ParamCFG: "number", ParamDenoise: "number", ParamFPS: "number", ParamSeconds: "number",
}

// Config is everything about a template except the workflow itself.
type Config struct {
	// Params maps a parameter to the node inputs it fills, written
	// "<node id>.inputs.<input name>" (for example "6.inputs.text").
	Params map[string][]string `json:"params"`
	// Outputs are the ids of the nodes whose files are the result.
	Outputs  []string `json:"outputs"`
	Defaults Defaults `json:"defaults"`
	Limits   Limits   `json:"limits"`
}

// Defaults are used when a request leaves a parameter out. Zero means "keep
// what the workflow already says".
type Defaults struct {
	Width          int     `json:"width,omitempty"`
	Height         int     `json:"height,omitempty"`
	Batch          int     `json:"batch,omitempty"`
	Steps          int     `json:"steps,omitempty"`
	CFG            float64 `json:"cfg,omitempty"`
	Denoise        float64 `json:"denoise,omitempty"`
	Frames         int     `json:"frames,omitempty"`
	FPS            float64 `json:"fps,omitempty"`
	Seconds        float64 `json:"seconds,omitempty"`
	NegativePrompt string  `json:"negative_prompt,omitempty"`
}

// Limits bound what a request may ask for. Zero means no limit beyond the
// built-in ceilings (MaxSide, MaxBatchCeiling, …).
type Limits struct {
	MaxWidth   int     `json:"max_width,omitempty"`
	MaxHeight  int     `json:"max_height,omitempty"`
	MaxBatch   int     `json:"max_batch,omitempty"`
	MaxSteps   int     `json:"max_steps,omitempty"`
	MaxFrames  int     `json:"max_frames,omitempty"`
	MaxSeconds float64 `json:"max_seconds,omitempty"`
	// SizeMultiple rounds width and height down to a multiple (8 for SD
	// latents, 16 or 32 for video models). 0 = 8.
	SizeMultiple int `json:"size_multiple,omitempty"`
	// FrameStep and FrameOffset shape frame counts the model accepts:
	// Wan wants 4k+1 frames (step 4, offset 1). seconds × fps is rounded
	// up to the next allowed count.
	FrameStep   int `json:"frame_step,omitempty"`
	FrameOffset int `json:"frame_offset,omitempty"`
	// MaxQueue refuses new work (503, Retry-After) while the engine
	// already has this many prompts running or waiting. 0 = no check.
	MaxQueue int `json:"max_queue,omitempty"`
	// TimeoutSeconds bounds how long Janus waits for an image (or audio)
	// before it cancels the prompt and answers 504. 0 = the gateway's
	// media timeout.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// Built-in ceilings that apply even when a template sets no limit.
const (
	MaxSide         = 8192
	MaxBatchCeiling = 16
	MaxStepsCeiling = 1000
	MaxFramesCeil   = 2000
	MaxPromptRunes  = 20000
)

// Inputs is what one request asks for. Nil pointers and empty strings mean
// "not given".
type Inputs struct {
	Prompt         string
	NegativePrompt *string
	Width, Height  *int
	Batch          *int
	Seed           *int64
	Steps          *int
	CFG            *float64
	Denoise        *float64
	Frames         *int
	FPS            *float64
	Seconds        *float64
	// Image is the name ComfyUI gave an uploaded input image.
	Image string
}

// Resolved is what a filled-in template will make, for metering and for
// the reply.
type Resolved struct {
	Width, Height int
	Batch         int
	Seed          int64
	SeedSet       bool
	Steps         int
	Frames        int
	FPS           float64
	// Seconds is the length of a video or audio result (frames ÷ fps for
	// video), 0 when unknown.
	Seconds float64
}

// InputError is a request value the template refuses. Param names the
// request field.
type InputError struct {
	Param   string
	Message string
}

func (e *InputError) Error() string { return e.Message }

func inputErr(param, format string, args ...any) error {
	return &InputError{Param: param, Message: fmt.Sprintf(format, args...)}
}

// Path is one parsed "<node>.inputs.<name>".
type Path struct {
	Node  string
	Input string
}

func (p Path) String() string { return p.Node + ".inputs." + p.Input }

// ParsePath reads "<node>.inputs.<name>". The short form "<node>.<name>" is
// accepted too.
func ParsePath(raw string) (Path, error) {
	raw = strings.TrimSpace(raw)
	node, rest, ok := strings.Cut(raw, ".")
	if !ok || node == "" || rest == "" {
		return Path{}, fmt.Errorf("%q is not a node input path; write it as <node id>.inputs.<input name>, for example 6.inputs.text", raw)
	}
	name := strings.TrimPrefix(rest, "inputs.")
	if name == "" || strings.Contains(name, ".") {
		return Path{}, fmt.Errorf("%q is not a node input path; write it as <node id>.inputs.<input name>, for example 6.inputs.text", raw)
	}
	return Path{Node: node, Input: name}, nil
}

// Graph is a workflow in API format: node id → node.
type Graph map[string]*Node

// Node is one node of an API-format workflow.
type Node struct {
	ClassType string         `json:"class_type"`
	Inputs    map[string]any `json:"inputs"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

// ParseGraph reads an API-format workflow. The UI format (the one the
// editor saves with plain Save, with "nodes" and "links" arrays) is refused
// with a pointer to Export (API).
func ParseGraph(raw []byte) (Graph, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("the workflow is empty; paste the JSON from ComfyUI's Workflow → Export (API)")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("the workflow is not a JSON object: %v", err)
	}
	if _, ui := probe["nodes"]; ui {
		if _, links := probe["links"]; links {
			return nil, fmt.Errorf("this is the editor's workflow format, not the API format; in ComfyUI use Workflow → Export (API) and paste that file")
		}
	}
	if p, ok := probe["prompt"]; ok && len(probe) <= 3 {
		// A saved /prompt request body: take the graph inside it.
		raw = p
	}
	var g Graph
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, fmt.Errorf("the workflow is not in API format (node id → {class_type, inputs}): %v", err)
	}
	if len(g) == 0 {
		return nil, fmt.Errorf("the workflow has no nodes")
	}
	for id, n := range g {
		if n == nil || strings.TrimSpace(n.ClassType) == "" {
			return nil, fmt.Errorf("node %s has no class_type; this is not an API-format workflow (use Workflow → Export (API))", id)
		}
		if n.Inputs == nil {
			n.Inputs = map[string]any{}
		}
	}
	return g, nil
}

// Clone deep-copies the graph through JSON so filling never touches the
// stored template.
func (g Graph) Clone() Graph {
	b, _ := json.Marshal(g)
	var out Graph
	_ = json.Unmarshal(b, &out)
	return out
}

// NodeIDs returns the node ids in a stable (numeric-aware) order.
func (g Graph) NodeIDs() []string {
	ids := make([]string, 0, len(g))
	for id := range g {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, ea := strconv.Atoi(ids[i])
		b, eb := strconv.Atoi(ids[j])
		if ea == nil && eb == nil {
			return a < b
		}
		return ids[i] < ids[j]
	})
	return ids
}

// isLink reports a node input wired to another node's output: [id, index].
func isLink(v any) bool {
	arr, ok := v.([]any)
	if !ok || len(arr) != 2 {
		return false
	}
	_, s := arr[0].(string)
	_, n := arr[1].(float64)
	return s && n
}

// Mapped reports whether a parameter is mapped to at least one input.
func (c Config) Mapped(param string) bool { return len(c.Params[param]) > 0 }

// sizeMultiple is the rounding for width and height.
func (l Limits) sizeMultiple() int {
	if l.SizeMultiple > 0 {
		return l.SizeMultiple
	}
	return 8
}

// Fill writes a request into a copy of the template's graph. It applies
// defaults, enforces the limits and returns what will be made. prefix is
// written into every output node's filename_prefix so a finished job's files
// are easy to find (and clean up) on the engine's disk.
func Fill(g Graph, c Config, in Inputs, prefix string) (Graph, Resolved, error) {
	out := g.Clone()
	var res Resolved
	set := func(param string, v any) {
		for _, raw := range c.Params[param] {
			p, err := ParsePath(raw)
			if err != nil {
				continue
			}
			if n := out[p.Node]; n != nil {
				n.Inputs[p.Input] = v
			}
		}
	}
	// current reads the workflow's own value of a mapped number.
	current := func(param string) float64 {
		for _, raw := range c.Params[param] {
			p, err := ParsePath(raw)
			if err != nil {
				continue
			}
			if n := out[p.Node]; n != nil {
				if f, ok := n.Inputs[p.Input].(float64); ok {
					return f
				}
			}
		}
		return 0
	}

	// Prompt.
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" && c.Mapped(ParamPrompt) {
		return nil, res, inputErr("prompt", "A prompt is required")
	}
	if n := len([]rune(prompt)); n > MaxPromptRunes {
		return nil, res, inputErr("prompt", "The prompt is %d characters; this model takes at most %d", n, MaxPromptRunes)
	}
	if c.Mapped(ParamPrompt) {
		set(ParamPrompt, prompt)
	}
	if c.Mapped(ParamNegativePrompt) {
		neg := c.Defaults.NegativePrompt
		if in.NegativePrompt != nil {
			neg = *in.NegativePrompt
		}
		if neg != "" || in.NegativePrompt != nil {
			set(ParamNegativePrompt, neg)
		}
	}

	// Size.
	pick := func(req *int, def int, param string) int {
		if req != nil {
			return *req
		}
		if def > 0 {
			return def
		}
		return int(current(param))
	}
	w, h := pick(in.Width, c.Defaults.Width, ParamWidth), pick(in.Height, c.Defaults.Height, ParamHeight)
	if c.Mapped(ParamWidth) || c.Mapped(ParamHeight) {
		if (in.Width != nil || in.Height != nil) && !(c.Mapped(ParamWidth) && c.Mapped(ParamHeight)) {
			return nil, res, inputErr("size", "This model makes one fixed size; leave size out")
		}
		m := c.Limits.sizeMultiple()
		for _, v := range []struct {
			name string
			val  *int
			max  int
		}{{"width", &w, c.Limits.MaxWidth}, {"height", &h, c.Limits.MaxHeight}} {
			if *v.val < m {
				return nil, res, inputErr("size", "The %s must be at least %d pixels", v.name, m)
			}
			limit := v.max
			if limit <= 0 || limit > MaxSide {
				limit = MaxSide
			}
			if *v.val > limit {
				return nil, res, inputErr("size", "The %s %d is larger than this model allows (%d)", v.name, *v.val, limit)
			}
			*v.val -= *v.val % m
		}
		set(ParamWidth, w)
		set(ParamHeight, h)
		res.Width, res.Height = w, h
	} else if in.Width != nil || in.Height != nil {
		// A fixed-size template: any requested size that is not exactly
		// what it makes is refused rather than silently ignored.
		if fw, fh := int(current(ParamWidth)), int(current(ParamHeight)); fw == 0 || in.Width == nil || in.Height == nil || *in.Width != fw || *in.Height != fh {
			return nil, res, inputErr("size", "This model makes one fixed size; leave size out")
		}
	}

	// Batch (n).
	batch := 1
	if in.Batch != nil {
		batch = *in.Batch
	} else if c.Defaults.Batch > 0 {
		batch = c.Defaults.Batch
	} else if v := int(current(ParamBatch)); v > 0 {
		batch = v
	}
	maxBatch := c.Limits.MaxBatch
	if maxBatch <= 0 || maxBatch > MaxBatchCeiling {
		maxBatch = MaxBatchCeiling
	}
	if batch < 1 {
		return nil, res, inputErr("n", "n must be at least 1")
	}
	if c.Mapped(ParamBatch) {
		if batch > maxBatch {
			return nil, res, inputErr("n", "n = %d is more than this model makes at once (%d)", batch, maxBatch)
		}
		set(ParamBatch, batch)
	} else if in.Batch != nil && batch != 1 {
		return nil, res, inputErr("n", "This model makes one result per request; leave n out or send 1")
	}
	res.Batch = batch

	// Seed: random when not given, so two requests differ.
	if c.Mapped(ParamSeed) {
		seed := rand.Int64N(1 << 50)
		if in.Seed != nil {
			seed = *in.Seed
			if seed < 0 {
				return nil, res, inputErr("seed", "The seed must be 0 or more")
			}
		}
		set(ParamSeed, seed)
		res.Seed, res.SeedSet = seed, true
	}

	// Steps.
	if c.Mapped(ParamSteps) {
		steps := pick(in.Steps, c.Defaults.Steps, ParamSteps)
		maxSteps := c.Limits.MaxSteps
		if maxSteps <= 0 || maxSteps > MaxStepsCeiling {
			maxSteps = MaxStepsCeiling
		}
		if in.Steps != nil && (steps < 1 || steps > maxSteps) {
			return nil, res, inputErr("steps", "steps must be between 1 and %d for this model", maxSteps)
		}
		if steps > 0 {
			set(ParamSteps, steps)
		}
		res.Steps = steps
	}

	// Guidance and img2img strength.
	floatParam := func(param, field string, req *float64, def, lo, hi float64) error {
		if !c.Mapped(param) {
			return nil
		}
		v := def
		if req != nil {
			v = *req
			if math.IsNaN(v) || v < lo || v > hi {
				return inputErr(field, "%s must be between %g and %g", field, lo, hi)
			}
		}
		if v != 0 || req != nil {
			set(param, v)
		}
		return nil
	}
	if err := floatParam(ParamCFG, "guidance_scale", in.CFG, c.Defaults.CFG, 0, 100); err != nil {
		return nil, res, err
	}
	if err := floatParam(ParamDenoise, "strength", in.Denoise, c.Defaults.Denoise, 0, 1); err != nil {
		return nil, res, err
	}

	// Frames, fps and seconds (video and audio length).
	fps := c.Defaults.FPS
	if in.FPS != nil {
		fps = *in.FPS
		if math.IsNaN(fps) || fps <= 0 || fps > 120 {
			return nil, res, inputErr("fps", "fps must be between 1 and 120")
		}
		if !c.Mapped(ParamFPS) && fps != c.Defaults.FPS {
			return nil, res, inputErr("fps", "This model makes one frame rate (%g); leave fps out", c.Defaults.FPS)
		}
	}
	if fps == 0 {
		fps = current(ParamFPS)
	}
	if c.Mapped(ParamFPS) && fps > 0 {
		set(ParamFPS, fps)
	}
	res.FPS = fps
	if c.Mapped(ParamFrames) {
		if in.Seconds != nil && c.Limits.MaxSeconds > 0 && *in.Seconds > c.Limits.MaxSeconds+0.01 {
			return nil, res, inputErr("seconds", "This model makes at most %g seconds; the request asks for %g", c.Limits.MaxSeconds, *in.Seconds)
		}
		frames := 0
		switch {
		case in.Frames != nil:
			frames = *in.Frames
		case in.Seconds != nil && fps > 0:
			frames = framesFor(*in.Seconds, fps, c.Limits)
		case c.Defaults.Frames > 0:
			frames = c.Defaults.Frames
		case c.Defaults.Seconds > 0 && fps > 0:
			frames = framesFor(c.Defaults.Seconds, fps, c.Limits)
		default:
			frames = int(current(ParamFrames))
		}
		maxFrames := c.Limits.MaxFrames
		if maxFrames <= 0 || maxFrames > MaxFramesCeil {
			maxFrames = MaxFramesCeil
		}
		if frames < 1 || frames > maxFrames {
			return nil, res, inputErr(lengthParam(in), "This model makes between 1 and %d frames; the request asks for %d", maxFrames, frames)
		}
		set(ParamFrames, frames)
		res.Frames = frames
		if fps > 0 {
			res.Seconds = math.Round(float64(max(frames-c.Limits.FrameOffset, 1))/fps*100) / 100
		}
	} else if in.Frames != nil {
		return nil, res, inputErr("num_frames", "This model makes one fixed length; leave num_frames out")
	}
	if c.Mapped(ParamSeconds) {
		secs := c.Defaults.Seconds
		if in.Seconds != nil {
			secs = *in.Seconds
		}
		if secs == 0 {
			secs = current(ParamSeconds)
		}
		if secs <= 0 {
			return nil, res, inputErr("seconds", "seconds must be more than 0")
		}
		set(ParamSeconds, secs)
		res.Seconds = secs
	} else if in.Seconds != nil && !c.Mapped(ParamFrames) && res.Seconds == 0 {
		return nil, res, inputErr("seconds", "This model makes one fixed length; leave seconds out")
	}
	if c.Limits.MaxSeconds > 0 && res.Seconds > c.Limits.MaxSeconds+0.01 {
		return nil, res, inputErr(lengthParam(in), "This model makes at most %g seconds; the request asks for %g", c.Limits.MaxSeconds, res.Seconds)
	}

	// Input image (edits, image-to-video).
	if in.Image != "" {
		if !c.Mapped(ParamImage) {
			return nil, res, inputErr("image", "This model does not take an input image")
		}
		set(ParamImage, in.Image)
	} else if c.Mapped(ParamImage) {
		return nil, res, inputErr("image", "This model needs an input image")
	}

	// Output file names: Janus's own folder and the job's prefix.
	if prefix != "" {
		for _, id := range c.Outputs {
			if n := out[id]; n != nil {
				if _, ok := n.Inputs["filename_prefix"].(string); ok {
					n.Inputs["filename_prefix"] = prefix
				}
			}
		}
	}
	return out, res, nil
}

func lengthParam(in Inputs) string {
	if in.Frames != nil {
		return "num_frames"
	}
	return "seconds"
}

// framesFor turns a length into a frame count the model accepts.
func framesFor(seconds, fps float64, l Limits) int {
	if seconds <= 0 || fps <= 0 || math.IsNaN(seconds) {
		return 0
	}
	f := int(math.Ceil(seconds*fps - 1e-9))
	if l.FrameStep > 1 {
		steps := int(math.Ceil(float64(f) / float64(l.FrameStep)))
		f = steps * l.FrameStep
	}
	return f + l.FrameOffset
}
