package customengine

// Preset is a built-in starting point for a template.
type Preset struct {
	ID          string    `json:"id"`
	Label       string    `json:"label"`
	Description string    `json:"description"`
	Template    *Template `json:"template"`
}

// Presets returns fresh copies of the built-in presets (callers may edit
// them). Every preset passes Validate.
func Presets() []Preset {
	out := make([]Preset, 0, len(presetSources))
	for _, p := range presetSources {
		t, err := Parse([]byte(p.raw))
		if err != nil {
			panic("customengine: preset " + p.id + ": " + err.Error())
		}
		out = append(out, Preset{ID: p.id, Label: p.label, Description: p.description, Template: t})
	}
	return out
}

var presetSources = []struct{ id, label, description, raw string }{
	{"openai_images", "OpenAI-compatible images API",
		"POST /v1/images/generations (JSON) and /v1/images/edits (multipart), answers read from data[].b64_json. Fits OpenAI itself and most servers that copy its images API.",
		`{"modalities":{"in":["text","image"],"out":["image"]},"operations":{
		"image":{"request":{"method":"POST","path":"/v1/images/generations","content_type":"json",
			"body":{"model":"{{model}}","prompt":"{{prompt}}","size":"{{size}}","n":"{{n}}","response_format":"b64_json"}},
			"response":{"mode":"sync","result":{"type":"base64","path":"$.data[0].b64_json"},"result_many":"$.data[*].b64_json","error":"$.error.message"},
			"limits":{"max_n":10,"timeout_seconds":300}},
		"image_edit":{"request":{"method":"POST","path":"/v1/images/edits","content_type":"multipart",
			"body":{"model":"{{model}}","prompt":"{{prompt}}","size":"{{size}}","n":"{{n}}","response_format":"b64_json"},
			"files":{"image":{"field":"image","as":"part"},"mask":{"field":"mask","as":"part"}}},
			"response":{"mode":"sync","result":{"type":"base64","path":"$.data[0].b64_json"},"result_many":"$.data[*].b64_json","error":"$.error.message"},
			"limits":{"max_n":10,"timeout_seconds":300}}}}`},
	{"openai_videos", "OpenAI-compatible videos API",
		"POST /v1/videos starts a job; GET /v1/videos/{id} polls it and GET /v1/videos/{id}/content returns the video file.",
		`{"modalities":{"in":["text","image"],"out":["video"]},"operations":{
		"video":{"request":{"method":"POST","path":"/v1/videos","content_type":"multipart",
			"body":{"model":"{{model}}","prompt":"{{prompt}}","size":"{{size}}","seconds":"{{seconds|string}}"},
			"files":{"image":{"field":"input_reference","as":"part"}}},
			"response":{"mode":"job","error":"$.error.message","job":{"id":"$.id",
				"poll":{"method":"GET","path":"/v1/videos/{{job_id}}"},"status":"$.status","done":["completed"],"failed":["failed"],
				"progress":"$.progress","error":"$.error.message","result":{"type":"raw"},
				"fetch":{"method":"GET","path":"/v1/videos/{{job_id}}/content"},"poll_seconds":10}},
			"limits":{"timeout_seconds":1800}}}}`},
	{"diffusers_example_server", "Diffusers example server",
		"The Hugging Face Diffusers example server: POST /v1/images/generations, the answer links the image at data[0].url.",
		`{"modalities":{"in":["text"],"out":["image"]},"operations":{
		"image":{"request":{"method":"POST","path":"/v1/images/generations","content_type":"json",
			"body":{"model":"{{model}}","prompt":"{{prompt}}"}},
			"response":{"mode":"sync","result":{"type":"url","path":"$.data[0].url"},"error":"$.detail"},
			"limits":{"timeout_seconds":600}}}}`},
	{"diffusers_server_async", "Diffusers async server",
		"The Hugging Face Diffusers server-async example: POST /api/diffusers/inference, the answer lists image URLs under response.",
		`{"modalities":{"in":["text"],"out":["image"]},"operations":{
		"image":{"request":{"method":"POST","path":"/api/diffusers/inference","content_type":"json",
			"body":{"model":"{{model}}","prompt":"{{prompt}}","negative_prompt":"{{negative_prompt}}",
				"num_inference_steps":"{{steps}}","num_images_per_prompt":"{{n}}"}},
			"response":{"mode":"sync","result":{"type":"url","path":"$.response[0]"},"result_many":"$.response[*]","error":"$.detail"},
			"limits":{"max_n":4,"timeout_seconds":600}}}}`},
	{"hf_inference_endpoint_image", "Hugging Face Inference Endpoint (image)",
		"A text-to-image Inference Endpoint: POST / with {\"inputs\": prompt, \"parameters\": {...}}; the answer is the image itself.",
		`{"modalities":{"in":["text"],"out":["image"]},"operations":{
		"image":{"request":{"method":"POST","path":"/","content_type":"json","headers":{"Accept":"image/png"},
			"body":{"inputs":"{{prompt}}","parameters":{"negative_prompt":"{{negative_prompt}}","width":"{{width}}","height":"{{height}}",
				"num_inference_steps":"{{steps}}","guidance_scale":"{{guidance}}","seed":"{{seed}}"}}},
			"response":{"mode":"sync","result":{"type":"raw"},"error":"$.error"},
			"limits":{"size_multiple":8,"timeout_seconds":600}}}}`},
	{"hf_inference_endpoint_video", "Hugging Face Inference Endpoint (video)",
		"A text-to-video Inference Endpoint: POST / with {\"inputs\": prompt, \"parameters\": {...}}; the answer is the video itself.",
		`{"modalities":{"in":["text"],"out":["video"]},"operations":{
		"video":{"request":{"method":"POST","path":"/","content_type":"json","headers":{"Accept":"video/mp4"},
			"body":{"inputs":"{{prompt}}","parameters":{"negative_prompt":"{{negative_prompt}}","width":"{{width}}","height":"{{height}}",
				"num_frames":"{{frames}}","num_inference_steps":"{{steps}}","guidance_scale":"{{guidance}}","seed":"{{seed}}"}}},
			"response":{"mode":"sync","result":{"type":"raw"},"error":"$.error"},
			"limits":{"size_multiple":16,"frames_rule":"4k+1","max_frames":121,"default_fps":16,"timeout_seconds":1800}}}}`},
	{"replicate_style", "Replicate-style predictions",
		"POST /v1/predictions with {\"input\": {...}} starts a prediction; GET /v1/predictions/{id} polls it until succeeded; output holds the result URL(s).",
		`{"modalities":{"in":["text","image"],"out":["image","video"]},"operations":{
		"image":{"request":{"method":"POST","path":"/v1/predictions","content_type":"json",
			"body":{"version":"{{model}}","input":{"prompt":"{{prompt}}","negative_prompt":"{{negative_prompt}}","width":"{{width}}","height":"{{height}}",
				"num_outputs":"{{n}}","seed":"{{seed}}","num_inference_steps":"{{steps}}","guidance_scale":"{{guidance}}"}}},
			"response":{"mode":"job","error":"$.detail","job":{"id":"$.id","poll":{"method":"GET","path":"/v1/predictions/{{job_id}}"},
				"status":"$.status","done":["succeeded"],"failed":["failed","canceled"],"error":"$.error",
				"result":{"type":"url","path":"$.output[0]"},"cancel":{"method":"POST","path":"/v1/predictions/{{job_id}}/cancel"},"poll_seconds":2}},
			"limits":{"max_n":4,"timeout_seconds":600}},
		"video":{"request":{"method":"POST","path":"/v1/predictions","content_type":"json",
			"body":{"version":"{{model}}","input":{"prompt":"{{prompt}}","negative_prompt":"{{negative_prompt}}","num_frames":"{{frames}}",
				"fps":"{{fps}}","seed":"{{seed}}","image":"{{image|data_url}}"}}},
			"response":{"mode":"job","error":"$.detail","job":{"id":"$.id","poll":{"method":"GET","path":"/v1/predictions/{{job_id}}"},
				"status":"$.status","done":["succeeded"],"failed":["failed","canceled"],"error":"$.error",
				"result":{"type":"url","path":"$.output"},"cancel":{"method":"POST","path":"/v1/predictions/{{job_id}}/cancel"},"poll_seconds":5}},
			"limits":{"frames_rule":"4k+1","max_frames":121,"default_fps":16,"timeout_seconds":1800}}},
		"fetch_hosts":["replicate.delivery"]}`},
	{"fal_style", "fal-style queue",
		"A fal.ai-style queue (base URL https://queue.fal.run): POST /<app> returns request_id; GET /<app owner>/<app>/requests/{id}/status until COMPLETED; GET /<app owner>/<app>/requests/{id} holds the result. Replace fal-ai/flux with your app's path.",
		`{"modalities":{"in":["text","image"],"out":["image","video"]},"operations":{
		"image":{"request":{"method":"POST","path":"/fal-ai/flux/dev","content_type":"json",
			"body":{"prompt":"{{prompt}}","image_size":{"width":"{{width}}","height":"{{height}}"},"num_images":"{{n}}","seed":"{{seed}}",
				"num_inference_steps":"{{steps}}","guidance_scale":"{{guidance}}"}},
			"response":{"mode":"job","error":"$.detail","job":{"id":"$.request_id",
				"poll":{"method":"GET","path":"/fal-ai/flux/requests/{{job_id}}/status"},"status":"$.status","done":["COMPLETED"],"failed":["FAILED","ERROR"],
				"error":"$.error","result":{"type":"url","path":"$.images[0].url"},
				"fetch":{"method":"GET","path":"/fal-ai/flux/requests/{{job_id}}"},
				"cancel":{"method":"PUT","path":"/fal-ai/flux/requests/{{job_id}}/cancel"},"poll_seconds":2}},
			"limits":{"max_n":4,"timeout_seconds":600}},
		"video":{"request":{"method":"POST","path":"/fal-ai/wan-i2v","content_type":"json",
			"body":{"prompt":"{{prompt}}","negative_prompt":"{{negative_prompt}}","num_frames":"{{frames}}","frames_per_second":"{{fps}}",
				"seed":"{{seed}}","image_url":"{{image|data_url}}"}},
			"response":{"mode":"job","error":"$.detail","job":{"id":"$.request_id",
				"poll":{"method":"GET","path":"/fal-ai/wan-i2v/requests/{{job_id}}/status"},"status":"$.status","done":["COMPLETED"],"failed":["FAILED","ERROR"],
				"error":"$.error","result":{"type":"url","path":"$.video.url"},
				"fetch":{"method":"GET","path":"/fal-ai/wan-i2v/requests/{{job_id}}"},
				"cancel":{"method":"PUT","path":"/fal-ai/wan-i2v/requests/{{job_id}}/cancel"},"poll_seconds":5}},
			"limits":{"frames_rule":"4k+1","max_frames":121,"default_fps":16,"timeout_seconds":1800}}},
		"fetch_hosts":["fal.media","v3.fal.media"]}`},
	{"openai_speech", "OpenAI-compatible speech API",
		"POST /v1/audio/speech (JSON); the answer is the audio itself. Fits OpenAI and servers that copy its speech API (Kokoro-FastAPI, openedai-speech, Speaches).",
		`{"modalities":{"in":["text"],"out":["audio"]},"operations":{
		"speech":{"request":{"method":"POST","path":"/v1/audio/speech","content_type":"json",
			"body":{"model":"{{model}}","input":"{{input}}","voice":"{{voice}}","response_format":"{{format}}","speed":"{{speed}}","instructions":"{{instructions}}"}},
			"response":{"mode":"sync","result":{"type":"raw"},"error":"$.error.message"},
			"params":{"voice":{"default":"alloy"}},
			"limits":{"max_input_chars":4096,"timeout_seconds":120}}}}`},
	{"openai_transcriptions", "OpenAI-compatible transcriptions API",
		"POST /v1/audio/transcriptions (multipart, the audio in field file); the transcript is at text. Fits OpenAI, faster-whisper-server/Speaches and whisper.cpp's server.",
		`{"modalities":{"in":["audio"],"out":["text"]},"operations":{
		"transcribe":{"request":{"method":"POST","path":"/v1/audio/transcriptions","content_type":"multipart",
			"body":{"model":"{{model}}","language":"{{language}}","prompt":"{{prompt}}","temperature":"{{temperature}}","response_format":"json"},
			"files":{"file":{"field":"file","as":"part"}}},
			"response":{"mode":"sync","result":{"type":"text","path":"$.text"},"error":"$.error.message"},
			"usage":{"seconds":"$.usage.seconds"},
			"limits":{"timeout_seconds":300}}}}`},
	{"openai_embeddings", "OpenAI-compatible embeddings API",
		"POST /v1/embeddings with all inputs at once; vectors read from data[*].embedding, tokens from usage.prompt_tokens. Fits OpenAI, vLLM, Ollama's /v1 and most servers that copy the API.",
		`{"modalities":{"in":["text"],"out":["embedding"]},"operations":{
		"embed":{"request":{"method":"POST","path":"/v1/embeddings","content_type":"json",
			"body":{"model":"{{model}}","input":"{{input}}","dimensions":"{{dimensions}}","encoding_format":"float"}},
			"response":{"mode":"sync","result":{"type":"vectors","path":"$.data[*].embedding"},"error":"$.error.message"},
			"usage":{"tokens":"$.usage.prompt_tokens"},
			"limits":{"timeout_seconds":120}}}}`},
	{"tei_embeddings", "Hugging Face text-embeddings-inference (embed)",
		"TEI's own API: POST /embed with {\"inputs\": [...]}; the answer is the list of vectors.",
		`{"modalities":{"in":["text"],"out":["embedding"]},"operations":{
		"embed":{"request":{"method":"POST","path":"/embed","content_type":"json","body":{"inputs":"{{input}}","truncate":true}},
			"response":{"mode":"sync","result":{"type":"vectors","path":"$"},"error":"$.error"},
			"limits":{"timeout_seconds":120}}}}`},
	{"tei_rerank", "Hugging Face text-embeddings-inference (rerank)",
		"TEI's reranker API: POST /rerank with {\"query\", \"texts\"}; the answer lists {index, score}.",
		`{"modalities":{"in":["text","documents"],"out":["score"]},"operations":{
		"rerank":{"request":{"method":"POST","path":"/rerank","content_type":"json","body":{"query":"{{query}}","texts":"{{documents}}","truncate":true}},
			"response":{"mode":"sync","result":{"type":"scores","path":"$","index":"$.index","score":"$.score"},"error":"$.error"},
			"limits":{"timeout_seconds":120}}}}`},
	{"whisper_asr_webservice", "Whisper ASR webservice",
		"ahmetoner/whisper-asr-webservice: POST /asr (multipart, the audio in field audio_file) answering the transcript as plain text.",
		`{"modalities":{"in":["audio"],"out":["text"]},"operations":{
		"transcribe":{"request":{"method":"POST","path":"/asr?task=transcribe&encode=true&output=txt","content_type":"multipart",
			"files":{"file":{"field":"audio_file","as":"part"}}},
			"response":{"mode":"sync","result":{"type":"text"}},
			"limits":{"timeout_seconds":600}}}}`},
	{"openai_chat", "OpenAI-compatible chat API",
		"POST /v1/chat/completions with the messages as they are; the reply at choices[0].message.content. Streams with Server-Sent Events. Fits OpenAI-compatible servers Janus should reach through a template (vLLM, llama.cpp's server, LM Studio).",
		`{"modalities":{"in":["text"],"out":["text"]},"operations":{
		"chat":{"request":{"method":"POST","path":"/v1/chat/completions","content_type":"json",
			"body":{"model":"{{model}}","messages":"{{messages}}","max_tokens":"{{max_tokens}}","temperature":"{{temperature}}","top_p":"{{top_p}}",
				"stop":"{{stop}}","seed":"{{seed}}","stream":false}},
			"response":{"mode":"sync","result":{"type":"text","path":"$.choices[0].message.content"},"finish":"$.choices[0].finish_reason","error":"$.error.message"},
			"usage":{"prompt_tokens":"$.usage.prompt_tokens","completion_tokens":"$.usage.completion_tokens"},
			"stream":{"format":"sse","body":{"stream":true,"stream_options":{"include_usage":true}},"delta":"$.choices[0].delta.content",
				"finish":"$.choices[0].finish_reason","done":"[DONE]","error":"$.error.message"},
			"limits":{"timeout_seconds":300}}}}`},
	{"tgi_generate", "Hugging Face text-generation-inference",
		"TGI's own API: POST /generate with {\"inputs\": prompt, \"parameters\": {...}}; the reply at generated_text. Streams from /generate_stream (Server-Sent Events, token.text).",
		`{"modalities":{"in":["text"],"out":["text"]},"operations":{
		"chat":{"request":{"method":"POST","path":"/generate","content_type":"json",
			"body":{"inputs":"{{prompt_text}}","parameters":{"max_new_tokens":"{{max_tokens}}","temperature":"{{temperature}}","top_p":"{{top_p}}","seed":"{{seed}}","details":true}}},
			"response":{"mode":"sync","result":{"type":"text","path":"$.generated_text"},"finish":"$.details.finish_reason","error":"$.error"},
			"params":{"max_tokens":{"default":512}},
			"stream":{"format":"sse","path":"/generate_stream","delta":"$.token.text","finish":"$.details.finish_reason","error":"$.error"},
			"limits":{"timeout_seconds":300}}}}`},
	{"ollama_generate", "Ollama generate API",
		"Ollama's own API: POST /api/generate with {model, prompt, stream: false}; the reply at response, tokens from prompt_eval_count and eval_count. Streams newline-delimited JSON until done is true.",
		`{"modalities":{"in":["text"],"out":["text"]},"operations":{
		"chat":{"request":{"method":"POST","path":"/api/generate","content_type":"json",
			"body":{"model":"{{model}}","prompt":"{{prompt_text}}","stream":false,
				"options":{"num_predict":"{{max_tokens}}","temperature":"{{temperature}}","top_p":"{{top_p}}","seed":"{{seed}}"}}},
			"response":{"mode":"sync","result":{"type":"text","path":"$.response"},"finish":"$.done_reason","error":"$.error"},
			"usage":{"prompt_tokens":"$.prompt_eval_count","completion_tokens":"$.eval_count"},
			"stream":{"format":"ndjson","body":{"stream":true},"delta":"$.response","finish":"$.done_reason","done_path":"$.done","error":"$.error"},
			"limits":{"timeout_seconds":300}}}}`},
	{"koboldcpp", "KoboldCpp",
		"KoboldCpp's Kobold API: POST /api/v1/generate with {prompt, max_length}; the reply at results[0].text.",
		`{"modalities":{"in":["text"],"out":["text"]},"operations":{
		"chat":{"request":{"method":"POST","path":"/api/v1/generate","content_type":"json",
			"body":{"prompt":"{{prompt_text}}","max_length":"{{max_tokens}}","temperature":"{{temperature}}","top_p":"{{top_p}}","sampler_seed":"{{seed}}"}},
			"response":{"mode":"sync","result":{"type":"text","path":"$.results[0].text"},"finish":"$.results[0].finish_reason","error":"$.detail.msg"},
			"params":{"max_tokens":{"default":512}},
			"limits":{"timeout_seconds":300}}}}`},
	{"blank", "Blank",
		"A minimal text-to-image template to fill in: POST /generate with the prompt; the answer is the image itself.",
		`{"modalities":{"in":["text"],"out":["image"]},"operations":{
		"image":{"request":{"method":"POST","path":"/generate","content_type":"json","body":{"prompt":"{{prompt}}","size":"{{size}}"}},
			"response":{"mode":"sync","result":{"type":"raw"}},
			"limits":{}}}}`},
}
