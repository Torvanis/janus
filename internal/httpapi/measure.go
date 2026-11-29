package httpapi

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/usage"
)

// Measuring requests billed by something other than tokens.
//
// Images are billed per image, video per second, text-to-speech per
// character. Providers rarely say how many they billed, so Janus measures it:
// from the response where it says (the images it returned), else from the
// request (the characters sent, the seconds asked for), else the provider's
// documented default. The measurement is priced in applyUsage with the
// model's price line for the unit; without a line it is recorded as measured
// and unpriced.

// videoDefaultSeconds is each provider's documented length of a video when
// the request does not give one.
var videoDefaultSeconds = map[string]float64{
	"xai":    8, // docs.x.ai videos: duration 1-15, default 8 (extensions 2-10, default 6)
	"openai": 4, // Sora: seconds 4, 8 or 12, default 4
	"google": 8, // Veo: durationSeconds, default 8
}

// providersBillingVideoOnResult report a video's cost on the request that
// fetches the finished job (xAI's usage.cost_in_usd_ticks), so the request
// that starts it must not be billed as well.
var providersBillingVideoOnResult = map[string]bool{"xai": true}

// measureRequest reads what a request will be billed by from what the
// caller sent. provider is adapter.MetadataProvider's name for the upstream
// ("" when unknown). It returns nil for a request billed by tokens, and
// statusCheck for a request that only asks how a provider job is going or
// downloads its result: those run nothing and are never billed themselves.
//
// contentType is the request's Content-Type: a multipart form (image edits,
// a vLLM-Omni or SGLang video job, a transcription upload) is read by its
// text fields, the same names as the JSON body would carry.
func measureRequest(method, path, contentType string, body []byte, provider string) (m *usage.UnitUse, statusCheck, onResult bool) {
	p := strings.TrimRight(path, "/")
	var audioSeconds float64
	if form, ok := readForm(contentType, body); ok {
		body, audioSeconds = form.json(), form.audioSeconds
	}
	switch {
	case (strings.HasSuffix(p, "/audio/transcriptions") || strings.HasSuffix(p, "/audio/translations")) && method == http.MethodPost:
		// Billed per minute of audio. The provider's reply says how long
		// the audio was (refineFromResponse); until then, a WAV upload's
		// own header does.
		if audioSeconds > 0 {
			return &usage.UnitUse{Base: usage.LineAudioMinute, Quantity: audioSeconds / 60, Source: usage.MeasureRequest}, false, false
		}
		return nil, false, false

	case strings.HasSuffix(p, "/audio/speech") && method == http.MethodPost:
		var req struct {
			Input string `json:"input"`
		}
		if json.Unmarshal(body, &req) != nil || req.Input == "" {
			return nil, false, false
		}
		return &usage.UnitUse{Base: usage.LineCharacters, Quantity: float64(utf8.RuneCountInString(req.Input)), Source: usage.MeasureRequest}, false, false

	case (strings.HasSuffix(p, "/images/generations") || strings.HasSuffix(p, "/images/edits") || strings.HasSuffix(p, "/images/variations")) && method == http.MethodPost:
		// Edits and variations arrive as multipart forms; only n, size and
		// quality are read, and a form simply leaves them unset.
		var req struct {
			N          json.RawMessage `json:"n"`
			Size       string          `json:"size"`
			Quality    string          `json:"quality"`
			Resolution string          `json:"resolution"` // xAI: 1k, 1.5k, 2k
		}
		_ = json.Unmarshal(body, &req)
		n, src := 1.0, usage.MeasureDefault
		if v, ok := jsonNumber(req.N); ok && v >= 1 {
			n, src = v, usage.MeasureRequest
		}
		return &usage.UnitUse{Base: usage.LineImage, Quantity: n, Attrs: attrs("size", req.Size, "quality", req.Quality, "resolution", req.Resolution), Source: src}, false, false

	case isVideoPath(p):
		if method != http.MethodPost {
			return nil, true, false
		}
		var req struct {
			Duration      json.RawMessage `json:"duration"`
			Seconds       json.RawMessage `json:"seconds"`
			NumFrames     json.RawMessage `json:"num_frames"` // vLLM-Omni, SGLang Diffusion
			FPS           json.RawMessage `json:"fps"`
			Resolution    string          `json:"resolution"`
			Size          string          `json:"size"`
			GenerateAudio *bool           `json:"generate_audio"`
		}
		_ = json.Unmarshal(body, &req)
		secs, src := 0.0, usage.MeasureRequest
		frames, _ := jsonNumber(req.NumFrames)
		fps, _ := jsonNumber(req.FPS)
		if v, ok := jsonNumber(req.Duration); ok && v > 0 {
			secs = v
		} else if v, ok := jsonNumber(req.Seconds); ok && v > 0 {
			secs = v
		} else if frames > 0 && fps > 0 {
			// Self-hosted engines take a frame count and a frame rate.
			secs = math.Round(frames/fps*1000) / 1000
		} else if d, known := videoDefaultSeconds[provider]; known {
			secs, src = d, usage.MeasureDefault
			if provider == "xai" && strings.HasSuffix(p, "/extensions") {
				secs = 6
			}
		}
		if secs == 0 {
			return nil, false, false
		}
		res := strings.ToLower(strings.TrimSpace(req.Resolution))
		if res == "" {
			res = resolutionOfSize(req.Size)
		}
		audio := ""
		if req.GenerateAudio != nil {
			audio = map[bool]string{true: "yes", false: "no"}[*req.GenerateAudio]
		}
		return &usage.UnitUse{Base: usage.LineVideoSecond, Quantity: secs, Attrs: attrs("resolution", res, "audio", audio), Source: src},
			false, providersBillingVideoOnResult[provider]
	}
	return nil, false, false
}

// isVideoPath reports a video endpoint: /v1/videos, /v1/videos/generations,
// /v1/videos/{id}, /v1/videos/{id}/content, Veo's operations.
func isVideoPath(p string) bool {
	return strings.HasSuffix(p, "/videos") || strings.Contains(p, "/videos/")
}

// refineFromResponse corrects a measurement with what the provider's
// (OpenAI-shaped) response says, and returns the measurement in force:
//   - images: the number of images it returned;
//   - a video job: the length the provider accepted (`seconds` on the
//     OpenAI video object), when the caller did not say. Self-hosted
//     engines (vLLM-Omni, SGLang) have no documented default, so this is
//     what measures a job started without a length;
//   - speech to text: the length of the audio (`usage.seconds` with
//     `usage.type: duration`, or the verbose_json `duration`).
func refineFromResponse(m *usage.UnitUse, method, path string, payload []byte) *usage.UnitUse {
	p := strings.TrimRight(path, "/")
	switch {
	case m != nil && m.Base == usage.LineImage:
		var resp struct {
			Data []json.RawMessage `json:"data"`
		}
		if json.Unmarshal(payload, &resp) == nil && len(resp.Data) > 0 {
			m.Quantity, m.Source = float64(len(resp.Data)), usage.MeasureResponse
		}
	case method == http.MethodPost && isVideoPath(p) && (m == nil || m.Source == usage.MeasureDefault):
		var resp struct {
			Object  string          `json:"object"`
			Seconds json.RawMessage `json:"seconds"`
			Size    string          `json:"size"`
		}
		if json.Unmarshal(payload, &resp) != nil {
			break
		}
		secs, ok := jsonNumber(resp.Seconds)
		if !ok || secs <= 0 {
			break
		}
		if m == nil {
			return &usage.UnitUse{Base: usage.LineVideoSecond, Quantity: secs, Attrs: attrs("resolution", resolutionOfSize(resp.Size)), Source: usage.MeasureResponse}
		}
		m.Quantity, m.Source = secs, usage.MeasureResponse
	case method == http.MethodPost && (strings.HasSuffix(p, "/audio/transcriptions") || strings.HasSuffix(p, "/audio/translations")):
		var resp struct {
			Duration json.RawMessage `json:"duration"`
			Usage    struct {
				Type    string          `json:"type"`
				Seconds json.RawMessage `json:"seconds"`
			} `json:"usage"`
		}
		if json.Unmarshal(payload, &resp) != nil {
			break
		}
		secs, ok := 0.0, false
		if resp.Usage.Type == "duration" {
			secs, ok = jsonNumber(resp.Usage.Seconds)
		}
		if !ok || secs <= 0 {
			secs, ok = jsonNumber(resp.Duration)
		}
		if !ok || secs <= 0 {
			break
		}
		return &usage.UnitUse{Base: usage.LineAudioMinute, Quantity: secs / 60, Source: usage.MeasureResponse}
	}
	return m
}

// maxFormField bounds one text field read from a multipart form.
const maxFormField = 64 << 10

// form is the text fields of a multipart request, and what Janus can tell
// about its uploads without decoding them.
type form struct {
	fields map[string]string
	// audioSeconds is the length of an uploaded WAV file (its header
	// says), 0 for any other format.
	audioSeconds float64
}

// readForm reads a multipart/form-data body. ok is false for any other body.
// Uploaded files are skipped (never read as text); a text field over
// maxFormField is cut there.
func readForm(contentType string, body []byte) (*form, bool) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mt, "multipart/") || params["boundary"] == "" {
		return nil, false
	}
	f := &form{fields: map[string]string{}}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		name := part.FormName()
		if part.FileName() != "" {
			if f.audioSeconds == 0 && (name == "file" || name == "audio") {
				head, _ := io.ReadAll(io.LimitReader(part, 4096))
				f.audioSeconds = wavSeconds(head, part)
			}
			_ = part.Close()
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(part, maxFormField))
		_ = part.Close()
		if name == "" || !utf8.Valid(raw) {
			continue
		}
		if _, seen := f.fields[name]; !seen {
			f.fields[name] = string(raw)
		}
	}
	return f, true
}

// json is the form's text fields as a JSON object of strings (true and
// false as booleans), the shape the JSON readers expect; numbers sent as
// strings are read by jsonNumber.
func (f *form) json() []byte {
	out := map[string]any{}
	for k, v := range f.fields {
		switch strings.TrimSpace(v) {
		case "true":
			out[k] = true
		case "false":
			out[k] = false
		default:
			out[k] = v
		}
	}
	b, _ := json.Marshal(out)
	return b
}

// wavSeconds is the length of a RIFF/WAVE file from its fmt chunk's byte
// rate and its data chunk's size; head holds the first bytes, rest the
// remainder (drained to count the data when the header leaves the size
// open). 0 when it is not a WAV file the header describes.
func wavSeconds(head []byte, rest io.Reader) float64 {
	if len(head) < 12 || string(head[0:4]) != "RIFF" || string(head[8:12]) != "WAVE" {
		return 0
	}
	var byteRate uint32
	for off := 12; off+8 <= len(head); {
		id := string(head[off : off+4])
		size := binary.LittleEndian.Uint32(head[off+4 : off+8])
		body := off + 8
		switch id {
		case "fmt ":
			if body+12 <= len(head) {
				byteRate = binary.LittleEndian.Uint32(head[body+8 : body+12])
			}
		case "data":
			if byteRate == 0 {
				return 0
			}
			n := int64(size)
			if size == 0 || size == 0xFFFFFFFF {
				// Streamed WAV: the size was never filled in.
				more, _ := io.Copy(io.Discard, rest)
				n = int64(len(head)-body) + more
			}
			return float64(n) / float64(byteRate)
		}
		off = body + int(size) + int(size&1)
	}
	return 0
}

// jsonNumber reads a number sent as a JSON number or a numeric string.
func jsonNumber(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	}
	return 0, false
}

// resolutionOfSize turns "1280x720" into "720p" (the short side).
func resolutionOfSize(size string) string {
	w, h, ok := strings.Cut(strings.ToLower(strings.TrimSpace(size)), "x")
	if !ok {
		return ""
	}
	a, err1 := strconv.Atoi(w)
	b, err2 := strconv.Atoi(h)
	if err1 != nil || err2 != nil || a <= 0 || b <= 0 {
		return ""
	}
	return strconv.Itoa(min(a, b)) + "p"
}

// attrs builds a condition map from name/value pairs, lower-cased, leaving
// out values that are empty or could not be a condition value.
func attrs(kv ...string) map[string]string {
	out := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		v := strings.ToLower(strings.TrimSpace(kv[i+1]))
		if v != "" && len(v) <= 32 {
			out[kv[i]] = v
		}
	}
	return out
}
