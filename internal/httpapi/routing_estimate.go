package httpapi

import "bytes"

const (
	// inlineMediaTokens is what one inline picture (or clip) counts for: a
	// large photo costs most models one to a few thousand tokens, whatever
	// its size in bytes.
	inlineMediaTokens = 2000
	// inlinePDFBytesPerToken is the same for a PDF, whose cost grows with
	// its pages: about 2,000 tokens for every 64 KB of base64.
	inlinePDFBytesPerToken = 32
	// minInlineMediaBytes leaves short values in the text count.
	minInlineMediaBytes = 1 << 10
)

// estimateRequestTokens is a rough token count of a request body: four bytes
// a token for the text, and a flat allowance for each picture or file sent
// inline as base64, which would otherwise count one token for every four
// characters and make a photo look larger than a model's context window.
func estimateRequestTokens(body []byte) int64 {
	text, media := int64(len(body)), int64(0)
	for start := 0; ; {
		// Base64 holds no quotes, so an inline file is always one whole
		// piece between two of them.
		n := bytes.IndexByte(body[start:], '"')
		if n < 0 {
			return text/4 + media
		}
		if data := inlineData(body[:start], body[start:start+n]); len(data) >= minInlineMediaBytes {
			text -= int64(len(data))
			tokens := inlineMediaTokens
			if bytes.HasPrefix(data, []byte("JVBERi")) { // "%PDF-" in base64
				tokens = max(tokens, len(data)/inlinePDFBytesPerToken)
			}
			media += int64(tokens)
		}
		start += n + 1
	}
}

// inlineData returns the base64 in a JSON string: what follows ";base64," in
// a data URL, or the whole value of a "data" field (OpenAI's input_audio,
// Anthropic's and Gemini's inline sources). before is the body up to the
// string. nil when it is something else.
func inlineData(before, value []byte) []byte {
	const space = " \t\r\n"
	if len(value) < minInlineMediaBytes {
		return nil
	}
	if bytes.HasPrefix(value, []byte("data:")) {
		if _, data, ok := bytes.Cut(value, []byte(";base64,")); ok {
			return data
		}
		return nil
	}
	name, isValue := bytes.CutSuffix(bytes.TrimRight(bytes.TrimSuffix(before, []byte(`"`)), space), []byte(":"))
	if !isValue || !bytes.HasSuffix(bytes.TrimRight(name, space), []byte(`"data"`)) {
		return nil
	}
	// A "data" field may hold ordinary text too.
	for _, c := range value[:minInlineMediaBytes] {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '+', c == '/', c == '-', c == '_', c == '=', c == '\\':
		default:
			return nil
		}
	}
	return value
}
