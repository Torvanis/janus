package comfyui

import (
	"strings"
)

// Suggestion is a starting mapping for a pasted workflow. The editor shows
// it for the administrator to check; nothing is saved from it unread.
type Suggestion struct {
	Modality string   `json:"modality"`
	Config   Config   `json:"config"`
	Notes    []string `json:"notes"`
}

// textInputs are the prompt inputs of text-encoder nodes, by class.
var textInputs = map[string]string{
	"CLIPTextEncode":                      "text",
	"CLIPTextEncodeSDXL":                  "text_g",
	"CLIPTextEncodeFlux":                  "t5xxl",
	"CLIPTextEncodeSD3":                   "t5xxl",
	"CLIPTextEncodeHunyuanDiT":            "t5",
	"TextEncodeQwenImageEdit":             "prompt",
	"TextEncodeAceStepAudio":              "tags",
	"TextEncodeHunyuanVideo_ImageToVideo": "prompt",
}

// Suggest guesses a mapping: the positive and negative prompts from what the
// sampler is wired to, size and batch from the empty-latent node, seed and
// steps from the sampler, length and frame rate from the video nodes, the
// input image from LoadImage, and the output from the save node.
func Suggest(g Graph) Suggestion {
	s := Suggestion{Config: Config{Params: map[string][]string{}}}
	add := func(param, node, input string) {
		path := Path{Node: node, Input: input}.String()
		for _, p := range s.Config.Params[param] {
			if p == path {
				return
			}
		}
		s.Config.Params[param] = append(s.Config.Params[param], path)
	}
	num := func(n *Node, input string) (float64, bool) {
		v, ok := n.Inputs[input].(float64)
		return v, ok
	}
	linkTarget := func(v any) string {
		if arr, ok := v.([]any); ok && len(arr) == 2 {
			if id, ok := arr[0].(string); ok {
				return id
			}
		}
		return ""
	}
	// textNodeBehind follows a conditioning link back to a text encoder,
	// through at most a few pass-through nodes (FluxGuidance, ConditioningZeroOut…).
	var textNodeBehind func(id string, depth int) (string, string)
	textNodeBehind = func(id string, depth int) (string, string) {
		n := g[id]
		if n == nil || depth > 4 {
			return "", ""
		}
		if in, ok := textInputs[n.ClassType]; ok {
			if _, isText := n.Inputs[in].(string); isText {
				return id, in
			}
		}
		for _, key := range []string{"conditioning", "positive", "conditioning_1", "conditioning_to"} {
			if t := linkTarget(n.Inputs[key]); t != "" {
				return textNodeBehind(t, depth+1)
			}
		}
		return "", ""
	}

	video, audio := false, false
	ids := g.NodeIDs()
	for _, id := range ids {
		n := g[id]
		class := n.ClassType
		switch {
		case videoOutputClasses[class]:
			video = true
			s.Config.Outputs = append(s.Config.Outputs, id)
		case audioOutputClasses[class]:
			audio = true
			s.Config.Outputs = append(s.Config.Outputs, id)
		}
	}
	if !video && !audio {
		for _, id := range ids {
			if imageOutputClasses[g[id].ClassType] && g[id].ClassType == "SaveImage" {
				s.Config.Outputs = append(s.Config.Outputs, id)
			}
		}
		if len(s.Config.Outputs) == 0 {
			for _, id := range ids {
				if imageOutputClasses[g[id].ClassType] {
					s.Config.Outputs = append(s.Config.Outputs, id)
				}
			}
		}
	}
	switch {
	case video:
		s.Modality = ModalityVideo
	case audio:
		s.Modality = ModalityAudio
	default:
		s.Modality = ModalityImage
	}

	for _, id := range ids {
		n := g[id]
		class := n.ClassType
		lower := strings.ToLower(class)

		// Samplers: prompts through their conditioning, seed, steps, cfg.
		if t := linkTarget(n.Inputs["positive"]); t != "" {
			if node, in := textNodeBehind(t, 0); node != "" {
				add(ParamPrompt, node, in)
			}
		}
		if t := linkTarget(n.Inputs["negative"]); t != "" {
			if node, in := textNodeBehind(t, 0); node != "" && !contains(s.Config.Params[ParamPrompt], Path{node, in}.String()) {
				add(ParamNegativePrompt, node, in)
			}
		}
		if strings.Contains(lower, "sampler") || class == "RandomNoise" || class == "BasicScheduler" || class == "CFGGuider" {
			for _, key := range []string{"seed", "noise_seed"} {
				if _, ok := num(n, key); ok {
					add(ParamSeed, id, key)
				}
			}
			if v, ok := num(n, "steps"); ok {
				add(ParamSteps, id, "steps")
				if s.Config.Defaults.Steps == 0 {
					s.Config.Defaults.Steps = int(v)
				}
			}
			if _, ok := num(n, "cfg"); ok {
				add(ParamCFG, id, "cfg")
			}
		}

		// Empty latents (and Wan/Hunyuan image-to-video latents): size,
		// batch and length.
		if strings.HasPrefix(class, "Empty") || strings.Contains(class, "ToVideo") || strings.Contains(lower, "latent") {
			if w, ok := num(n, "width"); ok {
				if h, ok := num(n, "height"); ok {
					add(ParamWidth, id, "width")
					add(ParamHeight, id, "height")
					if s.Config.Defaults.Width == 0 {
						s.Config.Defaults.Width, s.Config.Defaults.Height = int(w), int(h)
					}
				}
			}
			if _, ok := num(n, "batch_size"); ok && !video {
				add(ParamBatch, id, "batch_size")
			}
			for _, key := range []string{"length", "num_frames", "video_frames"} {
				if v, ok := num(n, key); ok {
					add(ParamFrames, id, key)
					if s.Config.Defaults.Frames == 0 {
						s.Config.Defaults.Frames = int(v)
					}
				}
			}
			if v, ok := num(n, "seconds"); ok && audio {
				add(ParamSeconds, id, "seconds")
				s.Config.Defaults.Seconds = v
			}
		}

		// Frame rate: where the video is assembled or saved.
		for _, key := range []string{"fps", "frame_rate"} {
			if v, ok := num(n, key); ok && (video || strings.Contains(lower, "video")) {
				add(ParamFPS, id, key)
				if s.Config.Defaults.FPS == 0 {
					s.Config.Defaults.FPS = v
				}
			}
		}

		// Input image.
		if class == "LoadImage" {
			if _, ok := n.Inputs["image"].(string); ok {
				add(ParamImage, id, "image")
				if t := denoiseOf(g); t != "" {
					add(ParamDenoise, t, "denoise")
				}
			}
		}
	}

	// No sampler wiring found: fall back to the text encoders by title.
	if !s.Config.Mapped(ParamPrompt) {
		for _, id := range ids {
			n := g[id]
			in, ok := textInputs[n.ClassType]
			if !ok {
				continue
			}
			title := strings.ToLower(metaTitle(n))
			if strings.Contains(title, "negative") {
				add(ParamNegativePrompt, id, in)
			} else if !s.Config.Mapped(ParamPrompt) {
				add(ParamPrompt, id, in)
			}
		}
	}

	if !s.Config.Mapped(ParamPrompt) {
		s.Notes = append(s.Notes, "No prompt input was found; map the text input of the positive prompt node by hand.")
	}
	if len(s.Config.Outputs) == 0 {
		s.Notes = append(s.Notes, "No save node was found; add a SaveImage, SaveVideo or SaveAudio node to the workflow.")
	}
	if video && s.Config.Defaults.FPS == 0 {
		s.Notes = append(s.Notes, "No frame rate was found; set the default fps so seconds can be turned into frames.")
	}
	if video && s.Config.Defaults.FPS > 0 && s.Config.Defaults.Frames > 0 && s.Config.Defaults.Frames%4 == 1 {
		// Wan, Hunyuan and LTX take 4k+1 frames.
		s.Config.Limits.FrameStep, s.Config.Limits.FrameOffset = 4, 1
	}
	return s
}

func denoiseOf(g Graph) string {
	for _, id := range g.NodeIDs() {
		n := g[id]
		if _, ok := n.Inputs["denoise"].(float64); ok && strings.Contains(strings.ToLower(n.ClassType), "sampler") {
			return id
		}
	}
	return ""
}

func metaTitle(n *Node) string {
	if n.Meta == nil {
		return ""
	}
	t, _ := n.Meta["title"].(string)
	return t
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
