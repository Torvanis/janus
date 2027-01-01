package usage

import "bytes"

// inlineMediaBytes is what one picture, sound or file sent inside a request
// adds to the byte estimate of its prompt: 1,000 tokens at 4 bytes each,
// about what providers bill for one photo (OpenAI 765-1,105, Anthropic up to
// 1,600). Its base64 is not text, so the ratio says nothing about it: a 4 MB
// photo would count as a million tokens.
const inlineMediaBytes = 4000

// minInlineBase64 is how long a base64 string has to be to be taken for a
// file. Shorter ones are ids and hashes, and cost next to nothing as text.
const minInlineBase64 = 1024

// PromptTextBytes is the size of a JSON request for EstimateTokensFromBytes:
// its bytes, with every picture, sound or file sent inside it (a data: URI, or
// a long base64 string outside the text fields) counted as inlineMediaBytes
// instead. It is never more than len(body). cut reports that body ends inside
// such a file, as the kept prefix of a very large request can: what follows is
// more of the same file, not text.
func PromptTextBytes(body []byte) (size int64, cut bool) {
	size = int64(len(body))
	if t := bytes.TrimLeft(body, " \t\r\n"); len(t) == 0 || (t[0] != '{' && t[0] != '[') {
		return size, false
	}
	var key []byte
	for i := 0; i < len(body); {
		open := bytes.IndexByte(body[i:], '"')
		if open < 0 {
			break
		}
		start := i + open + 1
		end, closed := jsonStringEnd(body, start)
		s := body[start:end]
		i = end + 1
		if closed {
			rest := bytes.TrimLeft(body[min(i, len(body)):], " \t\r\n")
			if len(rest) > 0 && rest[0] == ':' {
				key = s
				continue
			}
		}
		if inlineMedia(key, s) {
			size -= max(0, int64(len(s))-inlineMediaBytes)
			cut = !closed
		}
	}
	return size, cut
}

// jsonStringEnd finds the quote that closes the string starting at i.
func jsonStringEnd(b []byte, i int) (end int, closed bool) {
	for from := i; ; {
		q := bytes.IndexByte(b[from:], '"')
		if q < 0 {
			return len(b), false
		}
		end = from + q
		slashes := 0
		for end-slashes > i && b[end-slashes-1] == '\\' {
			slashes++
		}
		if slashes%2 == 0 {
			return end, true
		}
		from = end + 1
	}
}

// inlineMedia reports a JSON string that is a file's content. In a text field
// the model reads base64 as text, and the provider bills it as such.
func inlineMedia(key, s []byte) bool {
	switch string(key) {
	case "text", "content":
		return false
	}
	if bytes.HasPrefix(s, []byte("data:")) {
		return bytes.Contains(s[:min(len(s), 256)], []byte(";base64,"))
	}
	if len(s) < minInlineBase64 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '+', c == '/', c == '=', c == '-', c == '_', c == '\\':
		default:
			return false
		}
	}
	return true
}
