package comfyui

import "encoding/json"

// Starter is a built-in example template. Its model file names follow the
// ComfyUI tutorials; an administrator must check them against the files
// the engine really has before saving.
type Starter struct {
	Key         string          `json:"key"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Modality    string          `json:"modality"`
	Workflow    json.RawMessage `json:"workflow"`
	Config      Config          `json:"config"`
	// ModelFiles lists the files the workflow loads, folder/name.
	ModelFiles []string `json:"model_files"`
}

// Starters returns the built-in examples: SDXL text-to-image and Wan 2.2
// 5B text-to-video.
func Starters() []Starter {
	return []Starter{
		{
			Key:         "sdxl-txt2img",
			Name:        "example-sdxl-txt2img",
			Description: "Example: SDXL base text-to-image (1024×1024, 25 steps). Adjust the checkpoint name to a file in models/checkpoints.",
			Modality:    ModalityImage,
			Workflow:    json.RawMessage(sdxlWorkflow),
			Config: Config{
				Params: map[string][]string{
					ParamPrompt:         {"6.inputs.text"},
					ParamNegativePrompt: {"7.inputs.text"},
					ParamWidth:          {"5.inputs.width"},
					ParamHeight:         {"5.inputs.height"},
					ParamBatch:          {"5.inputs.batch_size"},
					ParamSeed:           {"3.inputs.seed"},
					ParamSteps:          {"3.inputs.steps"},
					ParamCFG:            {"3.inputs.cfg"},
				},
				Outputs:  []string{"9"},
				Defaults: Defaults{Width: 1024, Height: 1024, Steps: 25, CFG: 7, Batch: 1, NegativePrompt: "blurry, low quality, watermark, text"},
				Limits:   Limits{MaxWidth: 1536, MaxHeight: 1536, MaxBatch: 4, MaxSteps: 60, SizeMultiple: 8, MaxQueue: 8, TimeoutSeconds: 300},
			},
			ModelFiles: []string{"checkpoints/sd_xl_base_1.0.safetensors"},
		},
		{
			Key:         "wan22-5b-t2v",
			Name:        "example-wan22-5b-t2v",
			Description: "Example: Wan 2.2 TI2V 5B text-to-video (1280×704, 24 fps, up to 5 s). Adjust the model file names to the files in models/diffusion_models, text_encoders and vae.",
			Modality:    ModalityVideo,
			Workflow:    json.RawMessage(wanWorkflow),
			Config: Config{
				Params: map[string][]string{
					ParamPrompt:         {"6.inputs.text"},
					ParamNegativePrompt: {"7.inputs.text"},
					ParamWidth:          {"55.inputs.width"},
					ParamHeight:         {"55.inputs.height"},
					ParamFrames:         {"55.inputs.length"},
					ParamFPS:            {"57.inputs.fps"},
					ParamSeed:           {"3.inputs.seed"},
					ParamSteps:          {"3.inputs.steps"},
				},
				Outputs:  []string{"58"},
				Defaults: Defaults{Width: 1280, Height: 704, Steps: 20, FPS: 24, Seconds: 5},
				Limits: Limits{MaxWidth: 1280, MaxHeight: 1280, MaxSteps: 40, MaxFrames: 121, MaxSeconds: 5,
					SizeMultiple: 32, FrameStep: 4, FrameOffset: 1, MaxQueue: 4},
			},
			ModelFiles: []string{
				"diffusion_models/wan2.2_ti2v_5B_fp16.safetensors",
				"text_encoders/umt5_xxl_fp8_e4m3fn_scaled.safetensors",
				"vae/wan2.2_vae.safetensors",
			},
		},
	}
}

// StarterByKey finds a starter.
func StarterByKey(key string) (Starter, bool) {
	for _, s := range Starters() {
		if s.Key == key {
			return s, true
		}
	}
	return Starter{}, false
}

// sdxlWorkflow is ComfyUI's default text-to-image graph in API format with
// the SDXL base checkpoint.
const sdxlWorkflow = `{
  "3": {"class_type": "KSampler", "_meta": {"title": "KSampler"}, "inputs": {
    "seed": 156680208700286, "steps": 25, "cfg": 7, "sampler_name": "dpmpp_2m", "scheduler": "karras", "denoise": 1,
    "model": ["4", 0], "positive": ["6", 0], "negative": ["7", 0], "latent_image": ["5", 0]}},
  "4": {"class_type": "CheckpointLoaderSimple", "_meta": {"title": "Load Checkpoint"}, "inputs": {"ckpt_name": "sd_xl_base_1.0.safetensors"}},
  "5": {"class_type": "EmptyLatentImage", "_meta": {"title": "Empty Latent Image"}, "inputs": {"width": 1024, "height": 1024, "batch_size": 1}},
  "6": {"class_type": "CLIPTextEncode", "_meta": {"title": "Positive prompt"}, "inputs": {"text": "a photo of a lighthouse at dawn", "clip": ["4", 1]}},
  "7": {"class_type": "CLIPTextEncode", "_meta": {"title": "Negative prompt"}, "inputs": {"text": "blurry, low quality, watermark, text", "clip": ["4", 1]}},
  "8": {"class_type": "VAEDecode", "_meta": {"title": "VAE Decode"}, "inputs": {"samples": ["3", 0], "vae": ["4", 2]}},
  "9": {"class_type": "SaveImage", "_meta": {"title": "Save Image"}, "inputs": {"filename_prefix": "janus/ComfyUI", "images": ["8", 0]}}
}`

// wanWorkflow is ComfyUI's Wan 2.2 5B template (video_wan2_2_5B_ti2v)
// in API format, text-to-video (no start image).
const wanWorkflow = `{
  "37": {"class_type": "UNETLoader", "_meta": {"title": "Load Diffusion Model"}, "inputs": {"unet_name": "wan2.2_ti2v_5B_fp16.safetensors", "weight_dtype": "default"}},
  "38": {"class_type": "CLIPLoader", "_meta": {"title": "Load CLIP"}, "inputs": {"clip_name": "umt5_xxl_fp8_e4m3fn_scaled.safetensors", "type": "wan", "device": "default"}},
  "39": {"class_type": "VAELoader", "_meta": {"title": "Load VAE"}, "inputs": {"vae_name": "wan2.2_vae.safetensors"}},
  "48": {"class_type": "ModelSamplingSD3", "_meta": {"title": "ModelSamplingSD3"}, "inputs": {"shift": 8, "model": ["37", 0]}},
  "6": {"class_type": "CLIPTextEncode", "_meta": {"title": "Positive prompt"}, "inputs": {"text": "a red fox running through fresh snow, cinematic", "clip": ["38", 0]}},
  "7": {"class_type": "CLIPTextEncode", "_meta": {"title": "Negative prompt"}, "inputs": {"text": "static, blurry, low quality, watermark, subtitles", "clip": ["38", 0]}},
  "55": {"class_type": "Wan22ImageToVideoLatent", "_meta": {"title": "Wan22ImageToVideoLatent"}, "inputs": {"width": 1280, "height": 704, "length": 121, "batch_size": 1, "vae": ["39", 0]}},
  "3": {"class_type": "KSampler", "_meta": {"title": "KSampler"}, "inputs": {
    "seed": 898471028164125, "steps": 20, "cfg": 5, "sampler_name": "uni_pc", "scheduler": "simple", "denoise": 1,
    "model": ["48", 0], "positive": ["6", 0], "negative": ["7", 0], "latent_image": ["55", 0]}},
  "8": {"class_type": "VAEDecode", "_meta": {"title": "VAE Decode"}, "inputs": {"samples": ["3", 0], "vae": ["39", 0]}},
  "57": {"class_type": "CreateVideo", "_meta": {"title": "Create Video"}, "inputs": {"fps": 24, "images": ["8", 0]}},
  "58": {"class_type": "SaveVideo", "_meta": {"title": "Save Video"}, "inputs": {"filename_prefix": "janus/ComfyUI", "format": "auto", "codec": "auto", "video": ["57", 0]}}
}`
