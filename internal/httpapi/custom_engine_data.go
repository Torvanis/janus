package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Custom engines, the operations that make no images or video: speech
// (POST /v1/audio/speech), transcription (POST /v1/audio/transcriptions),
// embeddings (POST /v1/embeddings) and reranking (POST /v1/rerank). Each
// reads the standard request, fills the template, calls the engine once
// (embeddings with limits.one_input_per_call: once per input) and answers
// in the standard shape, metered like the built-in path for the endpoint:
//
//   - speech: the audio bytes; characters of input (measureRequest), or
//     the engine's usage.characters;
//   - transcription: {"text"} / text / verbose_json; seconds of audio from
//     the engine's usage.seconds (then reported like Whisper's duration
//     usage), else the WAV header measureRequest read, else the transcript
//     estimate applyUsage makes;
//   - embeddings: the OpenAI list; the engine's usage.tokens, else the
//     byte estimate applyUsage makes (AccountingBytes);
//   - rerank: results sorted by score; the engine's usage.tokens, else the
//     byte estimate.

// Bounds on one request.
const (
	customEngineMaxEmbedInputs = 2048
	customEngineMaxCalls       = 256
	customEngineMaxDocuments   = 1000
)

// customEngineDataRequest is a standard speech, transcription, embeddings
// or rerank request read into placeholder values.
type customEngineDataRequest struct {
	values map[string]any
	// sent lists the optional standard parameters the caller gave.
	sent []string
	// inputs are the embeddings inputs; oneString says the caller sent a
	// single string rather than a list.
	inputs    []string
	oneString bool
	// documents are the rerank documents as text.
	documents       []string
	topN            int
	returnDocuments bool
	// format is the speech response_format, the transcription
	// response_format or the embeddings encoding_format.
	format   string
	language string
}

// customEngineInputErr turns a template's refusal of a request value into
// a 400; nil for any other error.
func customEngineInputErr(err error) *APIError {
	var ie *customengine.InputError
	if !errors.As(err, &ie) {
		return nil
	}
	e := ErrInvalidRequest(strings.TrimSuffix(ie.Message, ".") + ".")
	if ie.Param != "" {
		e = e.WithParam(ie.Param)
	}
	return e
}

// checkInputChars applies limits.max_input_chars to one text.
func checkInputChars(lim customengine.Limits, param, what, text string) *APIError {
	if lim.MaxInputChars <= 0 {
		return nil
	}
	if n := utf8.RuneCountInString(text); n > lim.MaxInputChars {
		return ErrInvalidRequest(fmt.Sprintf("The %s is %d characters; this model takes at most %d.", what, n, lim.MaxInputChars)).WithParam(param)
	}
	return nil
}

// readCustomEngineDataRequest reads the caller's request for op.
func readCustomEngineDataRequest(op, modelName, contentType string, body []byte, lim customengine.Limits) (*customEngineDataRequest, *APIError) {
	q := &customEngineDataRequest{values: map[string]any{customengine.PhModel: modelName}}
	if op == customengine.OpTranscribe {
		return q, q.readTranscription(contentType, body)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, ErrInvalidRequest("The request body is not a JSON object.")
	}
	str := func(k string) (string, *APIError) {
		switch v := m[k].(type) {
		case nil:
			return "", nil
		case string:
			return v, nil
		}
		return "", ErrInvalidRequest(k + " must be a string.").WithParam(k)
	}
	num := func(k string) (*float64, *APIError) {
		v, ok := m[k]
		if !ok || v == nil || v == "" {
			return nil, nil
		}
		f, isNum := numberOf(v)
		if !isNum || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, ErrInvalidRequest(k + " must be a number.").WithParam(k)
		}
		return &f, nil
	}
	set := func(param string, v any) {
		q.values[param] = v
		q.sent = append(q.sent, param)
	}
	switch op {
	case customengine.OpSpeech:
		input, apiErr := str("input")
		if apiErr != nil {
			return nil, apiErr
		}
		if strings.TrimSpace(input) == "" {
			return nil, ErrInvalidRequest("input is required: the text to speak.").WithParam("input")
		}
		if apiErr := checkInputChars(lim, "input", "input", input); apiErr != nil {
			return nil, apiErr
		}
		q.values[customengine.PhInput] = input
		q.inputs = []string{input}
		for _, f := range []struct{ key, param string }{{"voice", customengine.PhVoice}, {"instructions", customengine.PhInstructions}} {
			v, apiErr := str(f.key)
			if apiErr != nil {
				return nil, apiErr
			}
			if v != "" {
				set(f.param, v)
			}
		}
		format, apiErr := str("response_format")
		if apiErr != nil {
			return nil, apiErr
		}
		q.format = strings.ToLower(strings.TrimSpace(format))
		if q.format != "" {
			set(customengine.PhFormat, q.format)
		} else {
			q.format = "mp3"
			q.values[customengine.PhFormat] = q.format
		}
		speed, apiErr := num("speed")
		if apiErr != nil {
			return nil, apiErr
		}
		if speed != nil {
			set(customengine.PhSpeed, *speed)
		}

	case customengine.OpEmbed:
		switch v := m["input"].(type) {
		case string:
			q.inputs, q.oneString = []string{v}, true
		case []any:
			for _, x := range v {
				s, ok := x.(string)
				if !ok {
					return nil, ErrInvalidRequest("This model takes text input: send a string or a list of strings, not token arrays.").WithParam("input")
				}
				q.inputs = append(q.inputs, s)
			}
		case nil:
		default:
			return nil, ErrInvalidRequest("input must be a string or a list of strings.").WithParam("input")
		}
		if len(q.inputs) == 0 || (q.oneString && q.inputs[0] == "") {
			return nil, ErrInvalidRequest("input is required: the text to embed.").WithParam("input")
		}
		if len(q.inputs) > customEngineMaxEmbedInputs {
			return nil, ErrInvalidRequest(fmt.Sprintf("input has %d items; at most %d are allowed.", len(q.inputs), customEngineMaxEmbedInputs)).WithParam("input")
		}
		if lim.OneInputPerCall && len(q.inputs) > customEngineMaxCalls {
			return nil, ErrInvalidRequest(fmt.Sprintf("This model embeds one input per call; send at most %d inputs.", customEngineMaxCalls)).WithParam("input")
		}
		for _, in := range q.inputs {
			if apiErr := checkInputChars(lim, "input", "input", in); apiErr != nil {
				return nil, apiErr
			}
		}
		if q.oneString {
			q.values[customengine.PhInput] = q.inputs[0]
		} else {
			q.values[customengine.PhInput] = q.inputs
		}
		dims, apiErr := num("dimensions")
		if apiErr != nil {
			return nil, apiErr
		}
		if dims != nil {
			if *dims < 1 || *dims != math.Trunc(*dims) {
				return nil, ErrInvalidRequest("dimensions must be a whole number of at least 1.").WithParam("dimensions")
			}
			set(customengine.PhDimensions, int(*dims))
		}
		enc, apiErr := str("encoding_format")
		if apiErr != nil {
			return nil, apiErr
		}
		switch q.format = strings.ToLower(enc); q.format {
		case "", "float", "base64":
		default:
			return nil, ErrInvalidRequest("encoding_format must be float or base64.").WithParam("encoding_format")
		}

	case customengine.OpRerank:
		query, apiErr := str("query")
		if apiErr != nil {
			return nil, apiErr
		}
		if strings.TrimSpace(query) == "" {
			return nil, ErrInvalidRequest("query is required.").WithParam("query")
		}
		if apiErr := checkInputChars(lim, "query", "query", query); apiErr != nil {
			return nil, apiErr
		}
		q.values[customengine.PhQuery] = query
		docs, _ := m["documents"].([]any)
		if len(docs) == 0 {
			return nil, ErrInvalidRequest("documents is required: a list of texts to rank.").WithParam("documents")
		}
		if len(docs) > customEngineMaxDocuments {
			return nil, ErrInvalidRequest(fmt.Sprintf("documents has %d items; at most %d are allowed.", len(docs), customEngineMaxDocuments)).WithParam("documents")
		}
		for i, d := range docs {
			text, ok := d.(string)
			if obj, isObj := d.(map[string]any); isObj {
				text, ok = obj["text"].(string)
			}
			if !ok {
				return nil, ErrInvalidRequest(fmt.Sprintf("documents[%d] must be a string or an object with text.", i)).WithParam("documents")
			}
			if apiErr := checkInputChars(lim, "documents", fmt.Sprintf("document %d", i), text); apiErr != nil {
				return nil, apiErr
			}
			q.documents = append(q.documents, text)
		}
		q.values[customengine.PhDocuments] = q.documents
		topN, apiErr := num("top_n")
		if apiErr != nil {
			return nil, apiErr
		}
		if topN != nil {
			if *topN < 1 || *topN != math.Trunc(*topN) {
				return nil, ErrInvalidRequest("top_n must be a whole number of at least 1.").WithParam("top_n")
			}
			q.topN = int(*topN)
			set(customengine.PhTopN, q.topN)
		}
		switch v := m["return_documents"].(type) {
		case nil:
		case bool:
			q.returnDocuments = v
		default:
			return nil, ErrInvalidRequest("return_documents must be true or false.").WithParam("return_documents")
		}
	}
	return q, nil
}

// readTranscription reads a transcription's multipart form.
func (q *customEngineDataRequest) readTranscription(contentType string, body []byte) *APIError {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return ErrInvalidRequest("Send the audio as a multipart form with the file in field file.").WithParam("file")
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	fields := map[string]string{}
	var file *customengine.File
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return ErrInvalidRequest("The multipart form cannot be read: " + err.Error() + ".")
		}
		name := part.FormName()
		if part.FileName() != "" || name == "file" {
			data, err := io.ReadAll(part)
			_ = part.Close()
			if err != nil {
				return ErrInvalidRequest("The multipart form cannot be read: " + err.Error() + ".")
			}
			if name == "file" && file == nil && len(data) > 0 {
				file = &customengine.File{Data: data, Filename: part.FileName(), ContentType: audioContentType(part.Header.Get("Content-Type"), part.FileName(), data)}
			}
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(part, maxFormField))
		_ = part.Close()
		if _, seen := fields[name]; !seen && utf8.Valid(raw) {
			fields[name] = strings.TrimSpace(string(raw))
		}
	}
	if file == nil {
		return ErrInvalidRequest("file is required: the audio to transcribe.").WithParam("file")
	}
	switch q.format = strings.ToLower(fields["response_format"]); q.format {
	case "", "json", "text", "verbose_json":
	default:
		return ErrInvalidRequest("This model can only return text or JSON: use response_format json, text or verbose_json.").WithParam("response_format")
	}
	q.values[customengine.PhFile] = file
	if file.Filename != "" {
		q.values[customengine.PhFilename] = file.Filename
	}
	q.values[customengine.PhFileContentType] = file.ContentType
	q.sent = append(q.sent, customengine.PhFile)
	for _, k := range []string{customengine.PhLanguage, customengine.PhPrompt} {
		if v := fields[k]; v != "" {
			q.values[k] = v
			q.sent = append(q.sent, k)
		}
	}
	q.language = fields["language"]
	if v := fields["temperature"]; v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return ErrInvalidRequest("temperature must be a number.").WithParam("temperature")
		}
		q.values[customengine.PhTemperature] = f
		q.sent = append(q.sent, customengine.PhTemperature)
	}
	return nil
}

// audioContentType is an upload's type: what the caller said, else what
// the bytes or the file name say.
func audioContentType(declared, filename string, data []byte) string {
	if mt, _, err := mime.ParseMediaType(declared); err == nil && mt != "application/octet-stream" {
		return mt
	}
	if sniffed := http.DetectContentType(data); sniffed != "application/octet-stream" && !strings.HasPrefix(sniffed, "text/") {
		return sniffed
	}
	if t := mime.TypeByExtension(strings.ToLower(filepath.Ext(filename))); t != "" {
		return t
	}
	return "application/octet-stream"
}

// customEngineDataResult is what the engine made.
type customEngineDataResult struct {
	audio     []byte
	audioType string
	text      string
	vectors   [][]float64
	scores    []customengine.Scored
	// used sums the usage paths over every call.
	used map[string]float64
}

// customEngineCaller sends one rendered request and returns the engine's
// 2xx answer.
type customEngineCaller func(rendered *customengine.Rendered) ([]byte, string, *APIError)

// customEngineDataRun fills the template, calls the engine (once, or once
// per embeddings input) and reads the result.
func (s *Server) customEngineDataRun(ctx context.Context, up *store.Upstream, model *store.Model, tpl *customengine.Template, sec *customengine.Section,
	op string, q *customEngineDataRequest, call customEngineCaller,
) (*customEngineDataResult, *APIError) {
	res := &customEngineDataResult{used: map[string]float64{}}
	once := func(values map[string]any) ([]byte, string, *APIError) {
		rendered, err := customengine.Render(sec, values)
		if err != nil {
			if e := customEngineInputErr(err); e != nil {
				return nil, "", e
			}
			return nil, "", ErrUpstreamUnavailable(up.Name).WithReason("The template of " + model.PublicName() + " cannot be filled: " + err.Error())
		}
		payload, ctype, apiErr := call(rendered)
		if apiErr != nil {
			return nil, "", apiErr
		}
		if len(sec.Usage) > 0 {
			if doc, err := customengine.DecodeJSON(payload); err == nil {
				for unit, n := range customengine.Usage(doc, sec.Usage) {
					res.used[unit] += n
				}
			}
		}
		return payload, ctype, nil
	}
	failed := func(err error) *APIError { return errCustomEngine(up.Name, err.Error()) }

	if op == customengine.OpEmbed && sec.Limits.OneInputPerCall {
		for _, in := range q.inputs {
			values := make(map[string]any, len(q.values))
			for k, v := range q.values {
				values[k] = v
			}
			values[customengine.PhInput] = in
			payload, _, apiErr := once(values)
			if apiErr != nil {
				return nil, apiErr
			}
			vecs, err := customengine.ExtractVectors(payload, sec.Response.Result, 1)
			if err != nil {
				return nil, failed(err)
			}
			res.vectors = append(res.vectors, vecs[0])
		}
		return res, nil
	}

	payload, ctype, apiErr := once(q.values)
	if apiErr != nil {
		return nil, apiErr
	}
	var err error
	switch op {
	case customengine.OpSpeech:
		media, xerr := customengine.ExtractResult(payload, ctype, sec.Response.Result, "")
		if xerr != nil {
			return nil, failed(xerr)
		}
		b, ct, xerr := s.customEngineMedia(ctx, up, model, tpl, media[0], sec.Limits.ResponseCap())
		if xerr != nil {
			return nil, failed(xerr)
		}
		mt, _, _ := mime.ParseMediaType(ct)
		if strings.Contains(mt, "json") || strings.HasPrefix(mt, "text/") || strings.HasPrefix(mt, "image/") || strings.HasPrefix(mt, "video/") {
			return nil, failed(fmt.Errorf("the engine's answer is %s, not audio", mt))
		}
		res.audio, res.audioType = b, speechContentType(mt, q.format)
	case customengine.OpTranscribe:
		res.text, err = customengine.ExtractText(payload, ctype, sec.Response.Result)
	case customengine.OpEmbed:
		res.vectors, err = customengine.ExtractVectors(payload, sec.Response.Result, len(q.inputs))
	case customengine.OpRerank:
		res.scores, err = customengine.ExtractScores(payload, sec.Response.Result, len(q.documents))
	}
	if err != nil {
		return nil, failed(err)
	}
	return res, nil
}

// speechContentType is the audio's type: the engine's when it says audio,
// else the one the requested format has (as OpenAI answers it).
func speechContentType(mt, format string) string {
	switch {
	case strings.HasPrefix(mt, "audio/"):
		return mt
	case mt == "application/ogg":
		return "audio/ogg"
	}
	if ct, ok := map[string]string{"mp3": "audio/mpeg", "opus": "audio/opus", "aac": "audio/aac", "flac": "audio/flac", "wav": "audio/wav", "pcm": "audio/pcm"}[format]; ok {
		return ct
	}
	if mt != "" {
		return mt
	}
	return "application/octet-stream"
}

// sortedScores orders scores best first (ties by document order) and
// keeps top n (0 = all).
func sortedScores(scores []customengine.Scored, n int) []customengine.Scored {
	out := append([]customengine.Scored(nil), scores...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Index < out[j].Index
	})
	if n > 0 && n < len(out) {
		out = out[:n]
	}
	return out
}

// float32Base64 is an embedding as OpenAI's encoding_format=base64 writes
// it: little-endian float32s, base64.
func float32Base64(v []float64) string {
	buf := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[4*i:], math.Float32bits(float32(f)))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// customEngineUsage makes the proxy read a custom engine answer's usage as
// Janus measured it (the engine's own count) rather than from the body.
type customEngineUsage struct {
	adapter.Adapter
	usage adapter.Usage
}

func (a customEngineUsage) ExtractUsage([]byte) (adapter.Usage, bool) {
	return a.usage, a.usage.Reported
}

// customEngineDataSend answers speech, transcription, embeddings and
// rerank requests. The usage it returns, when not nil, is what the engine
// reported and replaces the proxy's reading of the answer.
func (s *Server) customEngineDataSend(ctx context.Context, r *http.Request, upstream *store.Upstream, apiKey string, model *store.Model, requestedModel string,
	tpl *customengine.Template, op string, sec *customengine.Section, event *store.UsageEvent, body []byte,
) (*http.Response, *adapter.Usage, *APIError) {
	q, apiErr := readCustomEngineDataRequest(op, model.Name, r.Header.Get("Content-Type"), body, sec.Limits)
	if apiErr != nil {
		return nil, nil, apiErr
	}
	ignored, err := sec.CheckUnmapped(q.sent)
	if err != nil {
		if e := customEngineInputErr(err); e != nil {
			return nil, nil, e
		}
		return nil, nil, ErrInvalidRequest(err.Error())
	}
	extra := map[string]string{}
	if len(ignored) > 0 {
		extra[headerIgnoredParams] = strings.Join(ignored, ",")
	}
	event.Streaming = false
	event.ProviderCalls = 0 // a failed try at another member of a pool is not billed
	call := func(rendered *customengine.Rendered) ([]byte, string, *APIError) {
		event.ProviderCalls++
		return s.customEngineCall(ctx, upstream, apiKey, model, sec, rendered)
	}
	res, apiErr := s.customEngineDataRun(ctx, upstream, model, tpl, sec, op, q, call)
	if apiErr != nil {
		return nil, nil, apiErr
	}
	jsonAnswer := func(v any) *http.Response {
		b, _ := json.Marshal(v)
		return synthesized(http.StatusOK, "application/json", b, extra)
	}
	switch op {
	case customengine.OpSpeech:
		if chars := res.used["characters"]; chars > 0 {
			event.Measured = &usage.UnitUse{Base: usage.LineCharacters, Quantity: chars, Source: usage.MeasureResponse}
		}
		return synthesized(http.StatusOK, res.audioType, res.audio, extra), nil, nil

	case customengine.OpTranscribe:
		var reported *adapter.Usage
		secs := res.used["seconds"]
		if secs > 0 {
			// Like Whisper's duration usage: seconds of audio, priced by
			// the per-minute line.
			event.Measured = &usage.UnitUse{Base: usage.LineAudioMinute, Quantity: secs / 60, Source: usage.MeasureResponse}
			reported = &adapter.Usage{TokensIn: int64(math.Ceil(secs)), DurationBilled: true, Reported: true}
		}
		switch q.format {
		case "text":
			return synthesized(http.StatusOK, "text/plain; charset=utf-8", []byte(res.text), extra), reported, nil
		case "verbose_json":
			out := map[string]any{"task": "transcribe", "text": res.text}
			if q.language != "" {
				out["language"] = q.language
			}
			if secs > 0 {
				out["duration"] = secs
				out["usage"] = map[string]any{"type": "duration", "seconds": secs}
			}
			return jsonAnswer(out), reported, nil
		}
		out := map[string]any{"text": res.text}
		if secs > 0 {
			out["usage"] = map[string]any{"type": "duration", "seconds": secs}
		}
		return jsonAnswer(out), reported, nil

	case customengine.OpEmbed:
		var reported *adapter.Usage
		tokens := int64(res.used["tokens"])
		if tokens > 0 {
			reported = &adapter.Usage{TokensIn: tokens, Reported: true}
		} else {
			// The same estimate applyUsage records (AccountingBytes).
			tokens = usage.EstimateTokensFromBytes(estimatedPromptBytes(event))
		}
		data := make([]map[string]any, len(res.vectors))
		for i, v := range res.vectors {
			var emb any = v
			if q.format == "base64" {
				emb = float32Base64(v)
			}
			data[i] = map[string]any{"object": "embedding", "index": i, "embedding": emb}
		}
		return jsonAnswer(map[string]any{"object": "list", "data": data, "model": requestedModel,
			"usage": map[string]any{"prompt_tokens": tokens, "total_tokens": tokens}}), reported, nil

	default: // rerank
		var reported *adapter.Usage
		tokens := int64(res.used["tokens"])
		if tokens > 0 {
			reported = &adapter.Usage{TokensIn: tokens, Reported: true}
		} else {
			tokens = usage.EstimateTokensFromBytes(estimatedPromptBytes(event))
		}
		results := []map[string]any{}
		for _, sc := range sortedScores(res.scores, q.topN) {
			item := map[string]any{"index": sc.Index, "relevance_score": sc.Score}
			if q.returnDocuments {
				item["document"] = map[string]any{"text": q.documents[sc.Index]}
			}
			results = append(results, item)
		}
		return jsonAnswer(map[string]any{"id": event.RequestID, "model": requestedModel, "results": results,
			"usage": map[string]any{"total_tokens": tokens}}), reported, nil
	}
}
