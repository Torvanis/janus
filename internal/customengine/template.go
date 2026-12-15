// Package customengine runs administrator-made templates that translate the
// standard OpenAI API into any engine's own HTTP API ("custom engines").
//
// A template is ComfyUI's idea applied to plain HTTP: the administrator
// describes, per operation (image, image_edit, video, …), the request the
// engine expects (method, relative path, body with {{placeholders}}) and how
// to read its answer (where the result is, whether it is a job to poll).
// Callers keep using the OpenAI API; only the upstream edge knows about the
// template.
//
// This package holds everything that does not need the database or HTTP
// server: the template types and parsing (template.go), the JSONPath subset
// (path.go), filling a request in (render.go), reading answers (extract.go),
// saving-time checks (validate.go), built-in presets (presets.go), turning a
// curl command into a section (curlimport.go) and the compact job reference
// stored as the media job id (jobref.go).
package customengine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/torvanis/janus/internal/comfyui"
)

// Operations a template section can describe.
const (
	OpImage      = "image"
	OpImageEdit  = "image_edit"
	OpVideo      = "video"
	OpSpeech     = "speech"
	OpTranscribe = "transcribe"
	OpEmbed      = "embed"
	OpRerank     = "rerank"
	OpChat       = "chat"
)

// Operations lists every operation key a template may hold, in display
// order.
var Operations = []string{OpImage, OpImageEdit, OpVideo, OpSpeech, OpTranscribe, OpEmbed, OpRerank, OpChat}

// SupportedOperations are the operations this release runs. The others
// parse and validate structurally but are refused at save.
var SupportedOperations = map[string]bool{OpImage: true, OpImageEdit: true, OpVideo: true,
	OpSpeech: true, OpTranscribe: true, OpEmbed: true, OpRerank: true, OpChat: true}

// Modality values.
var (
	InModalities  = []string{"text", "image", "audio", "video", "documents"}
	OutModalities = []string{"text", "image", "video", "audio", "embedding", "score"}
)

// Placeholder names (the standard parameters a section can place).
const (
	PhPrompt         = "prompt"
	PhNegativePrompt = "negative_prompt"
	PhWidth          = "width"
	PhHeight         = "height"
	PhSize           = "size"
	PhN              = "n"
	PhSeed           = "seed"
	PhSteps          = "steps"
	PhGuidance       = "guidance"
	PhModel          = "model"
	PhImage          = "image"
	PhMask           = "mask"
	PhFrames         = "frames"
	PhFPS            = "fps"
	PhSeconds        = "seconds"
	// Speech, transcription, embeddings and reranking.
	PhInput           = "input"
	PhVoice           = "voice"
	PhFormat          = "format"
	PhSpeed           = "speed"
	PhInstructions    = "instructions"
	PhFile            = "file"
	PhFilename        = "filename"
	PhFileContentType = "file_content_type"
	PhLanguage        = "language"
	PhTemperature     = "temperature"
	PhDimensions      = "dimensions"
	PhQuery           = "query"
	PhDocuments       = "documents"
	PhTopN            = "top_n"
	// Chat.
	PhMessages   = "messages"
	PhPromptText = "prompt_text"
	PhSystem     = "system"
	PhMaxTokens  = "max_tokens"
	PhTopP       = "top_p"
	PhStop       = "stop"
	PhImages     = "images"
	// PhJobID is only valid in a job's poll, fetch and cancel paths.
	PhJobID = "job_id"
)

// Placeholders lists the placeholders each operation accepts.
var Placeholders = map[string][]string{
	OpImage: {PhPrompt, PhNegativePrompt, PhWidth, PhHeight, PhSize, PhN, PhSeed, PhSteps, PhGuidance, PhModel,
		PhImage, PhMask},
	OpImageEdit: {PhPrompt, PhNegativePrompt, PhWidth, PhHeight, PhSize, PhN, PhSeed, PhSteps, PhGuidance, PhModel,
		PhImage, PhMask},
	OpVideo: {PhPrompt, PhNegativePrompt, PhWidth, PhHeight, PhSize, PhFrames, PhFPS, PhSeconds, PhSeed, PhSteps,
		PhGuidance, PhModel, PhImage},
	OpSpeech:     {PhInput, PhVoice, PhFormat, PhSpeed, PhInstructions, PhModel},
	OpTranscribe: {PhFile, PhFilename, PhFileContentType, PhLanguage, PhPrompt, PhTemperature, PhModel},
	OpEmbed:      {PhInput, PhDimensions, PhModel},
	OpRerank:     {PhQuery, PhDocuments, PhTopN, PhModel},
	OpChat: {PhMessages, PhPromptText, PhSystem, PhMaxTokens, PhTemperature, PhTopP, PhStop, PhSeed, PhImages,
		PhModel},
}

// requiredPlaceholders are the placeholders each operation cannot run
// without; a template must place them and a request must give them.
var requiredPlaceholders = map[string][]string{
	OpImage:      {PhPrompt},
	OpImageEdit:  {PhPrompt}, // the image is checked before rendering
	OpVideo:      {PhPrompt},
	OpSpeech:     {PhInput},
	OpTranscribe: {PhFile},
	OpEmbed:      {PhInput},
	OpRerank:     {PhQuery, PhDocuments},
	// Chat needs messages or prompt_text; Validate checks one is placed.
	OpChat: {},
}

// UsageUnits lists the metered units a section's usage paths may name.
var UsageUnits = map[string][]string{
	OpImage:      {"seconds", "images"},
	OpImageEdit:  {"seconds", "images"},
	OpVideo:      {"seconds", "images"},
	OpSpeech:     {"characters"},
	OpTranscribe: {"seconds"},
	OpEmbed:      {"tokens"},
	OpRerank:     {"tokens"},
	OpChat:       {UsagePromptTokens, UsageCompletionTokens},
}

// resultTypes lists the result types each operation accepts.
var resultTypes = map[string][]string{
	OpSpeech:     {ResultRaw, ResultBase64, ResultURL, ResultDataURL},
	OpTranscribe: {ResultText},
	OpEmbed:      {ResultVectors},
	OpRerank:     {ResultScores},
	OpChat:       {ResultText},
}

// ResultTypesFor lists the result types an operation accepts.
func ResultTypesFor(op string) []string {
	if t, ok := resultTypes[op]; ok {
		return t
	}
	return []string{ResultRaw, ResultBase64, ResultURL, ResultDataURL}
}

// MediaOperation reports an operation that makes images or video (the
// phase 1 operations: jobs, result_many and the media limits apply).
func MediaOperation(op string) bool {
	return op == OpImage || op == OpImageEdit || op == OpVideo
}

// FilePlaceholders are the placeholders whose value is an input file.
var FilePlaceholders = map[string]bool{PhImage: true, PhMask: true, PhFile: true}

// Transforms lists the known {{param|transform}} names.
var Transforms = []string{"string", "number", "int", "base64", "data_url", "json", "first", "join", "list"}

// Content types a request can use.
const (
	ContentJSON      = "json"
	ContentMultipart = "multipart"
	ContentForm      = "form"
)

// Result types.
const (
	ResultRaw     = "raw"
	ResultBase64  = "base64"
	ResultURL     = "url"
	ResultDataURL = "data_url"
	// ResultText is a JSONPath to a string (a transcript), or the whole
	// answer when the path is empty.
	ResultText = "text"
	// ResultVectors is a JSONPath to an array of vectors, or to one
	// vector (limits.one_input_per_call).
	ResultVectors = "vectors"
	// ResultScores is a JSONPath to an array of scores aligned with the
	// documents, or to an array of objects read with Result.Index and
	// Result.Score.
	ResultScores = "scores"
)

// Response modes.
const (
	ModeSync = "sync"
	ModeJob  = "job"
)

// File placement kinds (FileSpec.As).
const (
	FileBase64  = "base64"
	FileDataURL = "data_url"
	FilePart    = "part"
)

// Size limits.
const (
	// MaxTemplateBytes bounds a saved template.
	MaxTemplateBytes = 256 << 10
	// MaxJobRefBytes bounds the job reference stored as the media job id.
	MaxJobRefBytes = 4 << 10
	// DefaultMaxResponseBytes caps an engine answer when the template sets
	// no limit.
	DefaultMaxResponseBytes = 256 << 20
	// DefaultPollSeconds is the job poll interval when the template sets
	// none.
	DefaultPollSeconds = 5
)

// Template is one custom engine model's definition (the JSON saved in
// custom_engine_model.template).
type Template struct {
	Modalities Modalities          `json:"modalities"`
	Operations map[string]*Section `json:"operations"`
	// FetchHosts are extra hosts result URLs may come from. Empty = the
	// upstream's own host only.
	FetchHosts []string `json:"fetch_hosts,omitempty"`
}

// Modalities say what the model takes and makes.
type Modalities struct {
	In  []string `json:"in"`
	Out []string `json:"out"`
}

// Section describes one operation.
type Section struct {
	Request  Request  `json:"request"`
	Response Response `json:"response"`
	// Usage maps a metered unit (seconds, images) to a JSONPath in the
	// answer (the job's final poll answer for jobs).
	Usage  map[string]string `json:"usage,omitempty"`
	Params Params            `json:"params,omitempty"`
	// Constants documents engine-only fixed values (they are already in
	// the body); shown in the UI only.
	Constants map[string]any `json:"constants,omitempty"`
	Limits    Limits         `json:"limits"`
	// ChatFormat is how prompt_text renders the conversation (chat):
	// plain (default) or chatml.
	ChatFormat string `json:"chat_format,omitempty"`
	// Stream says how the engine streams a chat reply (chat only).
	Stream *Stream `json:"stream,omitempty"`

	// op is the operation key the section was read under (set by Parse
	// and Template.Section); it decides the required placeholders.
	op string
}

// Request is the call that starts the work.
type Request struct {
	Method string `json:"method"`
	// Path is relative to the upstream's base URL, starts with "/" and may
	// use placeholders ({{model}}), URL-escaped when filled.
	Path string `json:"path"`
	// ContentType is json (default), multipart or form.
	ContentType string `json:"content_type,omitempty"`
	// Headers are extra non-secret headers. Credentials come from the
	// upstream's key and header policy.
	Headers map[string]string `json:"headers,omitempty"`
	// Body is the JSON tree (or the flat field set for multipart/form)
	// with placeholders in its string leaves.
	Body any `json:"body,omitempty"`
	// Files says where input files (image, mask) go.
	Files map[string]FileSpec `json:"files,omitempty"`
}

// FileSpec places one input file.
type FileSpec struct {
	// Field is the body key (dotted for nested JSON objects) or the
	// multipart field name.
	Field string `json:"field"`
	// As is base64, data_url or part (multipart file part). Default:
	// part for multipart, base64 otherwise.
	As string `json:"as,omitempty"`
}

// Response says how to read the engine's answer.
type Response struct {
	// Mode is sync (default; the answer carries the result) or job.
	Mode   string `json:"mode,omitempty"`
	Result Result `json:"result"`
	// ResultMany is a JSONPath (may use [*]) whose every match is one
	// result, for n > 1 images. Result.Type applies to each.
	ResultMany string `json:"result_many,omitempty"`
	// Error is a JSONPath to the engine's error message.
	Error string `json:"error,omitempty"`
	Job   *Job   `json:"job,omitempty"`
	// Finish is a JSONPath to the engine's finish reason (chat).
	Finish string `json:"finish,omitempty"`
	// FinishMap maps the engine's finish values to stop, length or
	// content_filter (chat; also used for streamed finish values).
	FinishMap map[string]string `json:"finish_map,omitempty"`
}

// Result locates the produced media.
type Result struct {
	// Type is raw (the whole answer body), base64, url or data_url; text,
	// vectors or scores for transcription, embeddings and reranking.
	Type string `json:"type"`
	// Path is a JSONPath; ignored for raw (and optional for text: empty
	// means the whole answer).
	Path string `json:"path,omitempty"`
	// Index and Score are JSONPaths read on each item of a scores result
	// that is an array of objects (for example $.index and $.score).
	// Without Index an item's position is its document's index.
	Index string `json:"index,omitempty"`
	Score string `json:"score,omitempty"`
}

// Job describes polling an engine job (Response.Mode = job). It travels
// inside the media job id (JobRef), so a running job keeps the version it
// started with.
type Job struct {
	ID       string   `json:"id"`
	Poll     Call     `json:"poll"`
	Status   string   `json:"status"`
	Done     []string `json:"done"`
	Failed   []string `json:"failed,omitempty"`
	Progress string   `json:"progress,omitempty"`
	Error    string   `json:"error,omitempty"`
	Result   Result   `json:"result"`
	// Fetch, when set, is called once the job is done; Result is read
	// from its answer instead of the poll answer (for engines that serve
	// the file at its own route, like OpenAI's /v1/videos/{id}/content).
	Fetch       *Call `json:"fetch,omitempty"`
	Cancel      *Call `json:"cancel,omitempty"`
	PollSeconds int   `json:"poll_seconds,omitempty"`
}

// Call is a method and a relative path ({{job_id}} and {{model}} allowed).
type Call struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// Params holds per-parameter settings by placeholder name.
type Params map[string]Param

// Param is one standard parameter's settings.
type Param struct {
	// Required refuses requests without the value (prompt is always
	// required).
	Required bool `json:"required,omitempty"`
	// Unmapped is what happens when a caller sends this parameter but the
	// section does not place it: ignore (default; reported in the
	// Janus-Ignored-Params header) or refuse (400).
	Unmapped string `json:"unmapped,omitempty"`
	// Default fills the placeholder when the caller leaves it out.
	Default any      `json:"default,omitempty"`
	Min     *float64 `json:"min,omitempty"`
	Max     *float64 `json:"max,omitempty"`
}

// Limits bound requests and answers.
type Limits struct {
	// SizeMultiple rounds width and height down to a multiple.
	SizeMultiple int `json:"size_multiple,omitempty"`
	MaxN         int `json:"max_n,omitempty"`
	// FramesRule shapes frame counts: "4k+1" = 1, 5, 9, …; "8k" = 8, 16, …
	FramesRule     string  `json:"frames_rule,omitempty"`
	MaxFrames      int     `json:"max_frames,omitempty"`
	DefaultFPS     float64 `json:"default_fps,omitempty"`
	TimeoutSeconds int     `json:"timeout_seconds,omitempty"`
	// MaxResponseBytes caps any answer read from the engine. 0 =
	// DefaultMaxResponseBytes.
	MaxResponseBytes int64 `json:"max_response_bytes,omitempty"`
	// OneInputPerCall (embeddings) calls the engine once per input with
	// {{input}} the one string; otherwise one call takes them all.
	OneInputPerCall bool `json:"one_input_per_call,omitempty"`
	// MaxInputChars bounds the text of one input (speech input, an
	// embedding input, a rerank query or document). 0 = no bound.
	MaxInputChars int `json:"max_input_chars,omitempty"`
}

// ResponseCap is the answer size cap to apply.
func (l Limits) ResponseCap() int64 {
	if l.MaxResponseBytes > 0 {
		return l.MaxResponseBytes
	}
	return DefaultMaxResponseBytes
}

// ParseFramesRule reads "Nk+M", "Nk" or "" into step and offset.
func ParseFramesRule(rule string) (step, offset int, err error) {
	rule = strings.ReplaceAll(strings.TrimSpace(rule), " ", "")
	if rule == "" {
		return 0, 0, nil
	}
	head, tail, hasOffset := strings.Cut(rule, "+")
	num, ok := strings.CutSuffix(head, "k")
	if !ok {
		return 0, 0, fmt.Errorf("frames_rule %q is not of the form Nk+M (for example 4k+1)", rule)
	}
	step = 1
	if num != "" {
		if step, err = strconv.Atoi(num); err != nil || step < 1 || step > 1000 {
			return 0, 0, fmt.Errorf("frames_rule %q is not of the form Nk+M (for example 4k+1)", rule)
		}
	}
	if hasOffset {
		if offset, err = strconv.Atoi(tail); err != nil || offset < 0 || offset > 1000 {
			return 0, 0, fmt.Errorf("frames_rule %q is not of the form Nk+M (for example 4k+1)", rule)
		}
	}
	return step, offset, nil
}

// FramesFor turns a length into a frame count the limits accept (the same
// rule ComfyUI templates use). 0 when seconds or fps is not positive.
func (l Limits) FramesFor(seconds, fps float64) int {
	step, offset, _ := ParseFramesRule(l.FramesRule)
	return comfyui.FramesFor(seconds, fps, comfyui.Limits{FrameStep: step, FrameOffset: offset})
}

// SecondsFor is the inverse of FramesFor: the length frames make at fps.
func (l Limits) SecondsFor(frames int, fps float64) float64 {
	if frames <= 0 || fps <= 0 {
		return 0
	}
	_, offset, _ := ParseFramesRule(l.FramesRule)
	return math.Round(float64(max(frames-offset, 1))/fps*100) / 100
}

// Parse reads a template. Unknown fields are refused so typos surface at
// save instead of silently doing nothing.
func Parse(raw []byte) (*Template, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("the template is empty")
	}
	if len(raw) > MaxTemplateBytes {
		return nil, fmt.Errorf("the template is %d bytes; at most %d are allowed", len(raw), MaxTemplateBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	var t Template
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("the template is not valid: %v", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("the template has trailing data after the JSON object")
	}
	for op, s := range t.Operations {
		if !slices.Contains(Operations, op) {
			return nil, fmt.Errorf("unknown operation %q; known: %s", op, strings.Join(Operations, ", "))
		}
		if s != nil {
			s.op = op
		}
	}
	return &t, nil
}

// Marshal writes a template as compact JSON.
func (t *Template) Marshal() ([]byte, error) { return json.Marshal(t) }

// Section returns the operation's section, nil when absent.
func (t *Template) Section(op string) *Section {
	if t == nil {
		return nil
	}
	s := t.Operations[op]
	if s != nil {
		s.op = op
	}
	return s
}

// OperationsFor lists the operations modalities imply, in Operations order.
func OperationsFor(in, out []string) []string {
	has := func(list []string, v string) bool { return slices.Contains(list, v) }
	set := map[string]bool{}
	text := has(in, "text")
	if has(out, "text") {
		if text {
			set[OpChat] = true
		}
		if has(in, "audio") {
			set[OpTranscribe] = true
		}
	}
	if has(out, "embedding") && text {
		set[OpEmbed] = true
	}
	if has(out, "image") && text {
		set[OpImage] = true
		if has(in, "image") {
			set[OpImageEdit] = true
		}
	}
	if has(out, "video") && (text || has(in, "image")) {
		set[OpVideo] = true
	}
	if has(out, "audio") && text {
		set[OpSpeech] = true
	}
	if has(out, "score") && has(in, "documents") {
		set[OpRerank] = true
	}
	var ops []string
	for _, op := range Operations {
		if set[op] {
			ops = append(ops, op)
		}
	}
	return ops
}

// placeholderAllowed reports whether a placeholder is known for an
// operation.
func placeholderAllowed(op, name string) bool { return slices.Contains(Placeholders[op], name) }
