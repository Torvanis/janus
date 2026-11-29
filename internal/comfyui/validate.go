package comfyui

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// NodeInfo is the part of GET /object_info Janus reads for one node class.
type NodeInfo struct {
	// Input holds "required", "optional" and "hidden" input specs.
	Input      map[string]map[string]any `json:"input"`
	OutputNode bool                      `json:"output_node"`
	Category   string                    `json:"category"`
	Module     string                    `json:"python_module"`
}

// HasInput reports whether the class declares an input with this name.
func (n NodeInfo) HasInput(name string) bool {
	for _, group := range []string{"required", "optional"} {
		if _, ok := n.Input[group][name]; ok {
			return true
		}
	}
	return false
}

// deniedNodes are custom node classes that read or write arbitrary files,
// fetch URLs from the engine's network, or run code. A template that uses
// one could turn a prompt into file access or code execution on the GPU
// host, so saving it needs the administrator's explicit override. Core
// ComfyUI nodes are not on the list: they read and write only inside
// ComfyUI's own models/input/output folders.
var deniedNodes = map[string]string{
	// WAS Node Suite: arbitrary paths.
	"Load Text File":            "reads any file on the engine",
	"Save Text File":            "writes any file on the engine",
	"Text Load Line From File":  "reads any file on the engine",
	"Text File History Loader":  "reads files on the engine",
	"Load Image Batch":          "reads images from any folder on the engine",
	"Image Load":                "reads an image from any path or URL",
	"Image Save":                "writes images to any folder on the engine",
	"Load Cache":                "reads pickled data from any path (code execution)",
	"Save Cache":                "writes files to any path",
	"Export API":                "writes files to any path",
	"Load Lora (path)":          "reads any file on the engine",
	"Image From URL":            "fetches URLs from the engine's network",
	"Load Image From URL":       "fetches URLs from the engine's network",
	"LoadImageFromUrl":          "fetches URLs from the engine's network",
	"LoadImageFromURL":          "fetches URLs from the engine's network",
	"LoadImageURL":              "fetches URLs from the engine's network",
	"LoadImageFromPath":         "reads an image from any path",
	"Load Image (Path)":         "reads an image from any path",
	"LoadImagesFromFolderKJ":    "reads images from any folder on the engine",
	"LoadVideosFromFolder":      "reads videos from any folder on the engine",
	"VHS_LoadVideoPath":         "reads a video from any path or URL",
	"VHS_LoadVideoFFmpegPath":   "reads a video from any path or URL",
	"VHS_LoadImagePath":         "reads an image from any path or URL",
	"VHS_LoadImagesPath":        "reads images from any folder on the engine",
	"VHS_LoadAudio":             "reads audio from any path",
	"LoadText|pysssss":          "reads text files on the engine",
	"SaveText|pysssss":          "writes text files on the engine",
	"AnyNode":                   "runs code an LLM writes",
	"AnyNodeLocal":              "runs code an LLM writes",
	"AnyNodeGemini":             "runs code an LLM writes",
	"AnyNodeOpenAICompatible":   "runs code an LLM writes",
	"Evaluate Integers":         "runs Python expressions",
	"Evaluate Floats":           "runs Python expressions",
	"Evaluate Strings":          "runs Python expressions",
	"Evaluate Examples":         "runs Python expressions",
	"ExecutePython":             "runs Python code",
	"PythonScript":              "runs Python code",
	"Exec Python Code Script":   "runs Python code",
	"ComfyUI-Python-Executor":   "runs Python code",
	"Simple Python Code Runner": "runs Python code",
}

// deniedPattern catches code-running nodes the list does not name.
var deniedPattern = regexp.MustCompile(`(?i)python|\bexec\b|exec[_ ]?code|execute[_ ]?(code|python|script|command)|\beval\b|evaluate|shell|subprocess|run[_ ]?(code|command)|code[_ ]?(exec|runner|interpreter)|system[_ ]?command`)

// DeniedReason says why a node class is on the deny list, or "".
func DeniedReason(class string) string {
	if why, ok := deniedNodes[class]; ok {
		return why
	}
	if deniedPattern.MatchString(class) {
		return "looks like it runs code"
	}
	return ""
}

// DeniedNodeClasses lists the named deny list (for documentation and the
// admin UI).
func DeniedNodeClasses() []string {
	out := make([]string, 0, len(deniedNodes))
	for k := range deniedNodes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Output node classes Janus knows the files of.
var (
	imageOutputClasses = map[string]bool{"SaveImage": true, "PreviewImage": true}
	videoOutputClasses = map[string]bool{"SaveVideo": true, "VHS_VideoCombine": true, "SaveWEBM": true, "SaveAnimatedWEBP": true, "SaveAnimatedPNG": true}
	audioOutputClasses = map[string]bool{"SaveAudio": true, "SaveAudioMP3": true, "SaveAudioOpus": true, "PreviewAudio": true}
)

// Problem is one finding about a template. Field names the part of the
// template it is about (workflow, params.prompt, outputs, …).
type Problem struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Report is the result of checking a template before it is saved.
type Report struct {
	Errors   []Problem `json:"errors"`
	Warnings []Problem `json:"warnings"`
	// Denied lists the deny-listed node classes the workflow uses.
	Denied []string `json:"denied,omitempty"`
	// Checked is true when the node classes were checked against the
	// engine's /object_info.
	Checked bool `json:"checked_against_engine"`
}

// OK reports whether the template can be saved.
func (r Report) OK() bool { return len(r.Errors) == 0 }

func (r *Report) errorf(field, format string, args ...any) {
	r.Errors = append(r.Errors, Problem{Field: field, Message: fmt.Sprintf(format, args...)})
}

func (r *Report) warnf(field, format string, args ...any) {
	r.Warnings = append(r.Warnings, Problem{Field: field, Message: fmt.Sprintf(format, args...)})
}

// Validate checks a template. info is the engine's /object_info, or nil
// when the engine could not be reached (the node checks are then skipped
// and a warning says so). allowUnsafe turns deny-list hits into warnings.
func Validate(g Graph, modality string, c Config, info map[string]NodeInfo, allowUnsafe bool) Report {
	var r Report
	switch modality {
	case ModalityImage, ModalityVideo, ModalityAudio:
	default:
		r.errorf("modality", "The modality must be image, video or audio")
	}
	if len(g) == 0 {
		r.errorf("workflow", "The workflow has no nodes")
		return r
	}
	if len(g) > 500 {
		r.errorf("workflow", "The workflow has %d nodes; templates take at most 500", len(g))
	}
	r.Checked = info != nil
	if info == nil {
		r.warnf("workflow", "The engine could not be reached, so node classes and inputs were not checked against it")
	}

	// Node classes: on the engine, and not on the deny list.
	for _, id := range g.NodeIDs() {
		n := g[id]
		if why := DeniedReason(n.ClassType); why != "" {
			r.Denied = append(r.Denied, n.ClassType)
			if allowUnsafe {
				r.warnf("workflow", "Node %s (%s) %s. It is allowed because \"Allow unsafe nodes\" is on", id, n.ClassType, why)
			} else {
				r.errorf("workflow", "Node %s (%s) %s, so Janus refuses it. Remove it, or turn on \"Allow unsafe nodes\" if you trust every person who can use this model", id, n.ClassType, why)
			}
		}
		if info != nil {
			if _, ok := info[n.ClassType]; !ok {
				r.errorf("workflow", "Node %s uses %s, which this ComfyUI does not have (a missing custom node?)", id, n.ClassType)
			}
		}
	}

	// Mapped parameters.
	known := map[string]bool{}
	for _, p := range Params {
		known[p] = true
	}
	params := make([]string, 0, len(c.Params))
	for p := range c.Params {
		params = append(params, p)
	}
	sort.Strings(params)
	for _, param := range params {
		field := "params." + param
		if !known[param] {
			r.errorf(field, "%s is not a parameter Janus fills; use one of %s", param, strings.Join(Params, ", "))
			continue
		}
		for _, raw := range c.Params[param] {
			p, err := ParsePath(raw)
			if err != nil {
				r.errorf(field, "%s", err.Error())
				continue
			}
			n := g[p.Node]
			if n == nil {
				r.errorf(field, "%s: the workflow has no node %s", raw, p.Node)
				continue
			}
			v, has := n.Inputs[p.Input]
			if has && isLink(v) {
				r.errorf(field, "%s: that input is wired to another node; map the node that makes the value instead", raw)
				continue
			}
			if !has {
				if ni, ok := info[n.ClassType]; info != nil && ok && ni.HasInput(p.Input) {
					r.warnf(field, "%s: the workflow does not set this input yet; Janus will", raw)
				} else {
					r.errorf(field, "%s: node %s (%s) has no input %q", raw, p.Node, n.ClassType, p.Input)
				}
				continue
			}
			switch paramKind[param] {
			case "string":
				if _, ok := v.(string); !ok {
					r.errorf(field, "%s holds %v, not text", raw, v)
				}
			case "int", "number":
				if _, ok := v.(float64); !ok {
					r.errorf(field, "%s holds %v, not a number", raw, v)
				}
			}
		}
	}
	if !c.Mapped(ParamPrompt) {
		r.errorf("params.prompt", "Map the prompt to the text input of the positive prompt node (for example the CLIPTextEncode text)")
	}
	if c.Mapped(ParamFrames) && c.Defaults.FPS <= 0 && !c.Mapped(ParamFPS) {
		r.warnf("defaults.fps", "Set the default fps so Janus can turn seconds into frames and bill seconds of video")
	}
	if modality == ModalityVideo && !c.Mapped(ParamFrames) && !c.Mapped(ParamSeconds) && c.Defaults.Seconds <= 0 {
		r.warnf("params.frames", "Map frames (or set default seconds) so Janus knows how long the video is and can bill it per second")
	}

	// Outputs.
	if len(c.Outputs) == 0 {
		r.errorf("outputs", "Name the output node whose files are the result (for example the SaveImage or SaveVideo node)")
	}
	for _, id := range c.Outputs {
		n := g[id]
		if n == nil {
			r.errorf("outputs", "The workflow has no node %s", id)
			continue
		}
		if ni, ok := info[n.ClassType]; info != nil && ok && !ni.OutputNode {
			r.errorf("outputs", "Node %s (%s) is not an output node; pick the node that saves the result", id, n.ClassType)
			continue
		}
		var want map[string]bool
		switch modality {
		case ModalityImage:
			want = imageOutputClasses
		case ModalityVideo:
			want = videoOutputClasses
		case ModalityAudio:
			want = audioOutputClasses
		}
		if want != nil && !want[n.ClassType] {
			r.warnf("outputs", "Node %s is a %s; Janus reads %s results from %s", id, n.ClassType, modality, strings.Join(sortedKeys(want), ", "))
		}
	}

	// Limits.
	l := c.Limits
	for name, v := range map[string]int{"max_width": l.MaxWidth, "max_height": l.MaxHeight, "max_batch": l.MaxBatch, "max_steps": l.MaxSteps,
		"max_frames": l.MaxFrames, "size_multiple": l.SizeMultiple, "frame_step": l.FrameStep, "frame_offset": l.FrameOffset,
		"max_queue": l.MaxQueue, "timeout_seconds": l.TimeoutSeconds} {
		if v < 0 {
			r.errorf("limits."+name, "%s cannot be negative", name)
		}
	}
	if l.MaxSeconds < 0 || c.Defaults.FPS < 0 || c.Defaults.Seconds < 0 {
		r.errorf("limits", "Lengths and frame rates cannot be negative")
	}
	sort.Strings(r.Denied)
	return r
}

func sortedKeys(m map[string]bool) []string {
	out := []string{}
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
