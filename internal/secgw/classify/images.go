package classify

import (
	"context"
	"errors"
	"time"

	dec "github.com/torvanis/janus/internal/classify"
)

// ImageDecider is a decision classifier that can look at pictures (a vision
// System One model). Image safety asks it one choice question per image.
type ImageDecider interface {
	// DecideImages asks questions about images (data URLs), with text as
	// short context.
	DecideImages(ctx context.Context, text string, images []string, questions []dec.Question) (dec.Result, error)
	// SupportsImages reports whether the wire format can carry images.
	SupportsImages() bool
}

// ErrNotImageModel is returned when an image check reaches a classifier
// that cannot take images (not a decision model, or the OpenAI Decisions
// dialect).
var ErrNotImageModel = errors.New("bound classifier cannot classify images: choose a vision decision model (System One wire format)")

// imageCharsEstimate is what one image counts as in the metering callback's
// input-character figure (the callback has no notion of images; the token
// count the server reports is what prices the call).
const imageCharsEstimate = 1

// SupportsImages implements ImageDecider.
func (d *DecisionClassifier) SupportsImages() bool {
	return d.Backend != nil && d.Backend.SupportsImages()
}

// DecideImages implements ImageDecider. The call is metered like every
// other decision call.
func (d *DecisionClassifier) DecideImages(ctx context.Context, text string, images []string, questions []dec.Question) (dec.Result, error) {
	if !d.SupportsImages() {
		return dec.Result{}, ErrNotImageModel
	}
	started := time.Now()
	r, err := d.Backend.ClassifyImages(ctx, text, images, questions)
	chars := len(text) + imageCharsEstimate*len(images)
	if d.decisionMeter != nil {
		d.decisionMeter(ctx, time.Since(started), chars, r, err)
	} else if d.meter != nil {
		d.meter(ctx, time.Since(started), chars, r.Usage, err)
	}
	return r, err
}

// SupportsImages delegates.
func (b *Breaker) SupportsImages() bool {
	d, ok := b.Inner.(ImageDecider)
	return ok && d.SupportsImages()
}

// DecideImages delegates, through the breaker like Decide.
func (b *Breaker) DecideImages(ctx context.Context, text string, images []string, questions []dec.Question) (dec.Result, error) {
	d, ok := b.Inner.(ImageDecider)
	if !ok || !d.SupportsImages() {
		return dec.Result{}, ErrNotImageModel
	}
	if b.Open() {
		return dec.Result{}, ErrBreakerOpen
	}
	r, err := d.DecideImages(ctx, text, images, questions)
	b.record(ctx, err, true)
	return r, err
}
