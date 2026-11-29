package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
	"strings"
)

// Janus keeps generated images and answers with its own links, so the
// engine is asked for the bytes, never for its own link: many self-hosted
// engines (vLLM-Omni, SGLang) refuse response_format=url outright, and an
// engine's link would point at an internal host anyway.

type keepAsURLKey struct{}

// withKeepAsURL marks a request whose caller asked for response_format=url
// while the body sent upstream asks for b64_json.
func withKeepAsURL(ctx context.Context) context.Context {
	return context.WithValue(ctx, keepAsURLKey{}, true)
}

func keepAsURL(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(keepAsURLKey{}).(bool)
	return v
}

// withResponseFormat returns body with response_format set to format, for
// JSON and multipart bodies. ok is false when the body could not be
// rewritten; the caller then sends the original.
func withResponseFormat(contentType string, body []byte, format string) (out []byte, newContentType string, ok bool) {
	mt, params, _ := mime.ParseMediaType(contentType)
	if strings.HasPrefix(mt, "multipart/") && params["boundary"] != "" {
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		if err := mw.SetBoundary(params["boundary"]); err != nil {
			return nil, "", false
		}
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, "", false
			}
			h := textproto.MIMEHeader{}
			for k, v := range part.Header {
				h[k] = v
			}
			w, err := mw.CreatePart(h)
			if err != nil {
				return nil, "", false
			}
			if part.FormName() == "response_format" && part.FileName() == "" {
				_, _ = io.WriteString(w, format)
				continue
			}
			if _, err := io.Copy(w, part); err != nil {
				return nil, "", false
			}
		}
		if err := mw.Close(); err != nil {
			return nil, "", false
		}
		return buf.Bytes(), contentType, true
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return nil, "", false
	}
	doc["response_format"], _ = json.Marshal(format)
	b, err := json.Marshal(doc)
	if err != nil {
		return nil, "", false
	}
	return b, contentType, true
}
