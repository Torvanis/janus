package classify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/torvanis/janus/internal/decisions"
)

// ErrImagesUnsupported is returned when images are sent to a classifier
// whose wire format has no place for them (the OpenAI Decisions dialect).
var ErrImagesUnsupported = errors.New("this classifier's wire format does not take images")

// SupportsImages reports whether this classifier's dialect can carry
// images. Only the System One dialect can (top-level "images"); whether the
// model behind it can actually see them is the administrator's choice of
// model (a text-only model answers as if no picture were there).
func (s *SystemOne) SupportsImages() bool { return s.Dialect != decisions.DialectOpenAI }

// ClassifyImages answers questions about one or more images, with text as
// the short context ("state"). Every question goes in one request: the
// images are the expensive part and are read once. images are data URLs.
func (s *SystemOne) ClassifyImages(ctx context.Context, text string, images []string, questions []Question) (Result, error) {
	if !s.SupportsImages() {
		return Result{}, ErrImagesUnsupported
	}
	if len(images) == 0 {
		return Result{}, errors.New("no images to classify")
	}
	for _, img := range images {
		if !strings.HasPrefix(img, "data:image/") {
			return Result{}, fmt.Errorf("image is not an image data URL")
		}
	}
	return s.callWith(ctx, text, images, questions)
}

// traceBody is the request body as a classifier trace keeps it: images are
// replaced by their size and a SHA-256, so a trace never stores a picture
// (which may be exactly the content the check exists to stop).
func traceBody(body []byte, images []string) []byte {
	if len(images) == 0 {
		return body
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return nil
	}
	redacted := make([]string, len(images))
	for i, img := range images {
		sum := sha256.Sum256([]byte(img))
		redacted[i] = fmt.Sprintf("<image %d bytes sha256:%s>", len(img), hex.EncodeToString(sum[:8]))
	}
	raw, _ := json.Marshal(redacted)
	m["images"] = raw
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(m) != nil {
		return nil
	}
	return bytes.TrimSpace(b.Bytes())
}
