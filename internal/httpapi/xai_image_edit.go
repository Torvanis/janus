package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
)

// xAI image edits.
//
// xAI's POST /v1/images/edits takes a JSON body, never the multipart form
// OpenAI's API (and every OpenAI SDK, and Chat's edit_image tool) sends
// (docs.x.ai "Image Editing": "The OpenAI SDK's images.edit() method is not
// supported ... the xAI API requires application/json"). Janus translates a
// form bound for xAI into xAI's shape:
//
//	{"model": "...", "prompt": "...",
//	 "image":  {"url": "data:image/png;base64,...", "type": "image_url"}}   (one picture)
//	 "images": [{"url": ..., "type": "image_url"}, ...]                      (several, up to five)
//
// plus n, response_format, aspect_ratio, resolution and user where given.
// OpenAI's size becomes aspect_ratio when it is one xAI names; fields xAI
// does not take (quality, background, output_format, mask, ...) are left
// out. A JSON edit request is the caller speaking xAI already and passes
// through untouched.

// xaiAspectRatios are the aspect_ratio values xAI's edit endpoint accepts
// (docs.x.ai REST reference, /v1/images/edits).
var xaiAspectRatios = map[string]bool{
	"1:1": true, "3:4": true, "4:3": true, "9:16": true, "16:9": true, "2:3": true, "3:2": true,
	"9:19.5": true, "19.5:9": true, "9:20": true, "20:9": true, "1:2": true, "2:1": true,
	"21:9": true, "5:2": true, "auto": true,
}

// isXAIUpstream reports a request served by xAI: a personal xAI plan, or
// an organization upstream at api.x.ai (identity from the configured host,
// as everywhere else).
func isXAIUpstream(upstream *store.Upstream, personal *personalRoute) bool {
	if personal != nil {
		return personal.provider != nil && personal.provider.ID() == "xai"
	}
	return upstream != nil && adapter.MetadataProvider(upstream.AdapterType, upstream.BaseURL) == "xai"
}

// isImageEditPath reports POST .../images/edits.
func isImageEditPath(method, path string) bool {
	return method == http.MethodPost && strings.HasSuffix(strings.TrimRight(path, "/"), "/images/edits")
}

// xaiImageEditJSON turns a multipart image-edit form into xAI's JSON body.
// ok is false when the body is not a form (JSON passes through) or the form
// cannot be read; the request is then sent as it came.
func xaiImageEditJSON(contentType string, body []byte) ([]byte, bool) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mt, "multipart/") || params["boundary"] == "" {
		return nil, false
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	fields := map[string]string{}
	images := []map[string]string{}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false
		}
		name := part.FormName()
		raw, err := io.ReadAll(part)
		_ = part.Close()
		if err != nil {
			return nil, false
		}
		switch name {
		case "image", "image[]", "images", "images[]":
			if part.FileName() == "" {
				// A link or data URL sent as a text field.
				if u := strings.TrimSpace(string(raw)); u != "" {
					images = append(images, map[string]string{"url": u, "type": "image_url"})
				}
				continue
			}
			if len(raw) == 0 {
				continue
			}
			mimeType := strings.ToLower(strings.TrimSpace(part.Header.Get("Content-Type")))
			if i := strings.IndexByte(mimeType, ';'); i >= 0 {
				mimeType = strings.TrimSpace(mimeType[:i])
			}
			if !strings.HasPrefix(mimeType, "image/") {
				mimeType = http.DetectContentType(raw)
			}
			images = append(images, map[string]string{
				"url":  "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(raw),
				"type": "image_url",
			})
		default:
			if part.FileName() == "" && name != "" {
				if _, seen := fields[name]; !seen {
					fields[name] = string(raw)
				}
			}
		}
	}
	out := map[string]any{}
	for _, k := range []string{"model", "response_format", "resolution", "user"} {
		if v := strings.TrimSpace(fields[k]); v != "" {
			out[k] = v
		}
	}
	if v, ok := fields["prompt"]; ok {
		out["prompt"] = v // sent exactly as written
	}
	if n, err := strconv.Atoi(strings.TrimSpace(fields["n"])); err == nil && n > 0 {
		out["n"] = n
	}
	if ar := strings.TrimSpace(fields["aspect_ratio"]); ar != "" {
		out["aspect_ratio"] = ar
	} else if ar := xaiAspectRatioOfSize(fields["size"]); ar != "" {
		out["aspect_ratio"] = ar
	}
	switch len(images) {
	case 0:
	case 1:
		out["image"] = images[0]
	default:
		out["images"] = images
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	return b, true
}

// xaiAspectRatioOfSize maps an OpenAI size ("1024x1536", "auto") to the
// xAI aspect_ratio it names; "" when xAI has no such ratio.
func xaiAspectRatioOfSize(size string) string {
	size = strings.ToLower(strings.TrimSpace(size))
	if size == "auto" {
		return "auto"
	}
	ws, hs, ok := strings.Cut(size, "x")
	if !ok {
		return ""
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(ws))
	h, err2 := strconv.Atoi(strings.TrimSpace(hs))
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return ""
	}
	g := gcdInt(w, h)
	ar := strconv.Itoa(w/g) + ":" + strconv.Itoa(h/g)
	if xaiAspectRatios[ar] {
		return ar
	}
	return ""
}

func gcdInt(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
