package httpapi

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"strings"
)

// rewriteBodyModelField replaces the model a request body names with the
// upstream's native name, for both body shapes the proxy carries: a JSON
// object (rewriteJSONModelField) and a multipart form (image edits, audio
// uploads), whose "model" field is replaced while every other part, file
// bytes included, is copied unchanged under the same boundary, so the
// request's Content-Type stays valid. ok is false when the body is neither
// or names no model.
func rewriteBodyModelField(body []byte, contentType, nativeName string) ([]byte, bool) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
		return rewriteJSONModelField(body, nativeName)
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, false
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	var out bytes.Buffer
	writer := multipart.NewWriter(&out)
	if writer.SetBoundary(boundary) != nil {
		return nil, false
	}
	found := false
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false
		}
		dst, err := writer.CreatePart(part.Header)
		if err != nil {
			return nil, false
		}
		if part.FormName() == "model" && part.FileName() == "" {
			found = true
			_, err = io.WriteString(dst, nativeName)
		} else {
			_, err = io.Copy(dst, part)
		}
		if err != nil {
			return nil, false
		}
	}
	if !found || writer.Close() != nil {
		return nil, false
	}
	return out.Bytes(), true
}
