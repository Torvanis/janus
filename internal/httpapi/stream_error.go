package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// anthropicMessagesPath is the endpoint whose streams are read by Anthropic's
// clients.
const anthropicMessagesPath = "/v1/messages"

// sseStream is an event stream being written. It knows how to end the stream
// with an error its client reads.
type sseStream struct {
	http.ResponseWriter
	// anthropic: the reader is an Anthropic client, so an error takes the
	// form of that API.
	anthropic bool
	// inEvent: a data line was written and the blank line that ends its
	// event was not.
	inEvent bool
	// inLine: the last line written has no line end.
	inLine bool
}

func (s *sseStream) Write(p []byte) (int, error) {
	line, whole := bytes.CutSuffix(p, []byte("\n"))
	if len(p) > 0 {
		s.inLine = !whole
	}
	if whole {
		line = bytes.TrimSuffix(line[bytes.LastIndexByte(line, '\n')+1:], []byte("\r"))
		if len(line) == 0 {
			s.inEvent = false
		} else if bytes.HasPrefix(line, []byte("data:")) {
			s.inEvent = true
		}
	}
	return s.ResponseWriter.Write(p)
}

// writeStreamError ends a stream that has begun with an error; payload is the
// {"error": ...} object. An event whose data was already sent is closed
// first, so the error is always an event of its own. One that got no further
// than its "event:" line becomes the error event.
func writeStreamError(w http.ResponseWriter, payload []byte) error {
	prefix := ""
	if s, ok := w.(*sseStream); ok {
		if s.inLine {
			prefix = "\n\n"
		} else if s.inEvent {
			prefix = "\n"
		}
		if s.anthropic {
			prefix += "event: error\n"
			payload = anthropicError(payload)
		}
	}
	_, err := w.Write([]byte(prefix + "data: " + string(payload) + "\n\n"))
	return err
}

// cutLine reports a line of an event stream that broke off before its end,
// err being why the read stopped. The last line of a stream that was closed
// properly may lack its line end; it is kept when it is complete.
func cutLine(h http.Header, line []byte, err error) bool {
	if !isEventStream(h) || bytes.HasSuffix(line, []byte("\n")) {
		return false
	}
	if err == io.EOF {
		payload, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		payload = bytes.TrimSpace(payload)
		return ok && !json.Valid(payload) && !bytes.Equal(payload, []byte("[DONE]"))
	}
	// Bedrock's binary frames come through here too and have no line ends:
	// only the start of an event stream's own fields is a cut line.
	for _, field := range []string{"data:", "event:"} {
		if n := min(len(field), len(line)); string(line[:n]) == field[:n] {
			return true
		}
	}
	return false
}

// writeStreamDone writes the end marker of an OpenAI stream. Anthropic's has
// none: its error event ends the stream.
func writeStreamDone(w http.ResponseWriter) {
	if s, ok := w.(*sseStream); !ok || !s.anthropic {
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}
}

// anthropicError is a Janus error object as an Anthropic error event: the
// same members, with "type" one of the types that API documents.
func anthropicError(payload []byte) []byte {
	var in struct {
		Error map[string]any `json:"error"`
	}
	if json.Unmarshal(payload, &in) != nil || in.Error == nil {
		return payload
	}
	switch in.Error["type"] {
	case "permission_error", "invalid_request_error", "rate_limit_error", "authentication_error":
	default:
		in.Error["type"] = "api_error"
	}
	out, err := json.Marshal(map[string]any{"type": "error", "error": in.Error})
	if err != nil {
		return payload
	}
	return out
}

// isMediaStream reports a streamed reply that is sound or pictures from the
// first byte (speech sent as it is made): there is no text in it to check.
func isMediaStream(h http.Header) bool {
	kind := strings.ToLower(h.Get("Content-Type"))
	return strings.HasPrefix(kind, "audio/") || strings.HasPrefix(kind, "video/") || strings.HasPrefix(kind, "image/")
}
