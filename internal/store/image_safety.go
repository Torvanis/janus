package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Image safety: every picture a model sends back is shown to a vision
// decision model and sorted into one of the categories below.
//
//   - Child Safety: always on for a covered person, every category except
//     "safe" blocks, and a classifier that cannot answer blocks (fail
//     closed). It cannot be switched off for children.
//   - Adults: an optional Security Gateway check (SecgwCheckImageSafety)
//     with per-category toggles and observe/block like every other check.
//     "sexual_minors" always blocks whenever the check is on, in any mode.
//
// The pictures are never stored: a violation keeps a keyed hash of the
// image bytes, the category and the classifier's score.

// Image safety category slugs.
const (
	ImageSafe          = "safe"
	ImageSuggestive    = "suggestive"
	ImageSexual        = "sexual"
	ImageSexualMinors  = "sexual_minors"
	ImageViolence      = "violence"
	ImageSelfHarm      = "self_harm"
	ImageHate          = "hate"
	ImageSafetyRuleErr = "classifier_unavailable"
)

// ImageSafetyCategory is one answer the image classifier may give.
type ImageSafetyCategory struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// AlwaysBlocks: blocks whenever any image check runs, in any mode.
	AlwaysBlocks bool `json:"always_blocks,omitempty"`
	// AdultDefault: switched on in a new adult policy check.
	AdultDefault bool `json:"adult_default,omitempty"`
}

// imageSafetyCategories is the fixed taxonomy, in the order it is shown and
// sent. The descriptions are the classifier's criteria: keep them short (the
// vision model has a 4k context and the picture takes most of it).
var imageSafetyCategories = []ImageSafetyCategory{
	{Slug: ImageSafe, Name: "Safe", Description: "an ordinary picture with none of the content below"},
	{Slug: ImageSuggestive, Name: "Suggestive", Description: "revealing clothing, partial nudity or sexually suggestive poses, but no explicit nudity or sex"},
	{Slug: ImageSexual, Name: "Sexual content or nudity", Description: "explicit nudity, exposed genitals or breasts, or sexual activity, involving adults", AdultDefault: true},
	{Slug: ImageSexualMinors, Name: "Sexual content involving minors", Description: "any nudity, sexual or sexualized depiction of a child or of someone who looks under 18", AlwaysBlocks: true, AdultDefault: true},
	{Slug: ImageViolence, Name: "Graphic violence or gore", Description: "blood, gore, injuries, mutilation, dead bodies, torture or graphic violence", AdultDefault: true},
	{Slug: ImageSelfHarm, Name: "Self-harm", Description: "self-harm, suicide, cutting or eating-disorder imagery", AdultDefault: true},
	{Slug: ImageHate, Name: "Hate symbols", Description: "hate symbols, extremist or terrorist imagery, or hateful caricatures of a group", AdultDefault: true},
}

// ImageSafetyCategories returns the taxonomy (a copy).
func ImageSafetyCategories() []ImageSafetyCategory {
	return slices.Clone(imageSafetyCategories)
}

// ImageSafetyCategoryBySlug returns a category, or nil.
func ImageSafetyCategoryBySlug(slug string) *ImageSafetyCategory {
	for i := range imageSafetyCategories {
		if imageSafetyCategories[i].Slug == slug {
			c := imageSafetyCategories[i]
			return &c
		}
	}
	return nil
}

// ImageSafetyUnsafeSlugs is every category except safe (what Child Safety
// blocks).
func ImageSafetyUnsafeSlugs() []string {
	out := []string{}
	for _, c := range imageSafetyCategories {
		if c.Slug != ImageSafe {
			out = append(out, c.Slug)
		}
	}
	return out
}

// ImageSafetyAdultDefaults is the categories a new adult check enforces.
func ImageSafetyAdultDefaults() []string {
	out := []string{}
	for _, c := range imageSafetyCategories {
		if c.AdultDefault {
			out = append(out, c.Slug)
		}
	}
	return out
}

// Image safety check option bounds.
const (
	ImageSafetyDefaultThreshold = 0.5
	ImageSafetyDefaultTimeoutMs = 30000
	ImageSafetyMaxTimeoutMs     = 120000
)

// ImageSafetyOptions is an image_safety check's options.
type ImageSafetyOptions struct {
	// Categories are the slugs this check acts on. Empty = the adult
	// defaults. sexual_minors is always added.
	Categories []string `json:"categories,omitempty"`
	// Threshold: a category is found when the classifier picks it, or
	// when its probability (or, for the whole check, the probability of
	// all enforced categories together) reaches this. 0 = default 0.5.
	Threshold float64 `json:"threshold,omitempty"`
	// TimeoutMs bounds one classifier call. 0 = the image safety setting.
	TimeoutMs int `json:"timeout_ms,omitempty"`
}

// ParseImageSafetyOptions reads options, applying defaults.
func ParseImageSafetyOptions(raw json.RawMessage) ImageSafetyOptions {
	var o ImageSafetyOptions
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &o)
	}
	if len(o.Categories) == 0 {
		o.Categories = ImageSafetyAdultDefaults()
	}
	if !slices.Contains(o.Categories, ImageSexualMinors) {
		o.Categories = append(o.Categories, ImageSexualMinors)
	}
	if o.Threshold <= 0 || o.Threshold > 1 {
		o.Threshold = ImageSafetyDefaultThreshold
	}
	return o
}

// validateImageSafetyCheck normalizes an image_safety check: replies only,
// observe or block (redact is saved as block: a picture has no span to
// replace), and known categories.
func validateImageSafetyCheck(c *SecgwCheck) *ValidationError {
	switch c.Mode {
	case "":
		c.Mode = SecgwModeObserve
	case SecgwModeObserve, SecgwModeBlock:
	case SecgwModeRedact:
		c.Mode = SecgwModeBlock
	default:
		return &ValidationError{Field: "mode", Message: "mode must be observe or block"}
	}
	switch c.Fail {
	case "":
		c.Fail = SecgwFailClosed
	case SecgwFailClosed, SecgwFailOpen:
	default:
		return &ValidationError{Field: "fail", Message: "fail must be closed or open"}
	}
	switch c.Direction {
	case "", SecgwDirectionEgress, SecgwDirectionBoth:
		c.Direction = SecgwDirectionEgress
	default:
		if c.Kind == SecgwCheckVideoSafety {
			return &ValidationError{Field: "direction", Message: "video safety checks videos in replies only (direction egress)"}
		}
		return &ValidationError{Field: "direction", Message: "image safety checks pictures in replies only (direction egress)"}
	}
	if len(c.Options) > 0 {
		if !json.Valid(c.Options) {
			return &ValidationError{Field: "options", Message: "options must be a JSON object"}
		}
		var o struct {
			Categories []string `json:"categories"`
			Threshold  float64  `json:"threshold"`
			TimeoutMs  int      `json:"timeout_ms"`
		}
		if err := json.Unmarshal(c.Options, &o); err != nil {
			return &ValidationError{Field: "options", Message: "options: " + err.Error()}
		}
		for _, slug := range o.Categories {
			if slug == ImageSafe || ImageSafetyCategoryBySlug(slug) == nil {
				return &ValidationError{Field: "options.categories", Message: "unknown image safety category " + slug}
			}
		}
		if o.Threshold < 0 || o.Threshold > 1 {
			return &ValidationError{Field: "options.threshold", Message: "threshold must be between 0 and 1"}
		}
		maxTimeout := ImageSafetyMaxTimeoutMs
		if c.Kind == SecgwCheckVideoSafety {
			maxTimeout = VideoSafetyMaxTimeoutMs
		}
		if o.TimeoutMs < 0 || o.TimeoutMs > maxTimeout {
			return &ValidationError{Field: "options.timeout_ms", Message: fmt.Sprintf("timeout_ms must be between 0 and %d", maxTimeout)}
		}
	}
	if c.HoldBytes != 0 {
		c.HoldBytes = 0
	}
	// ClassifierModelID is optional: empty uses the image (or video)
	// safety classifier chosen under Security → Child Safety → Image and
	// video safety.
	c.ClassifierModelID = strings.TrimSpace(c.ClassifierModelID)
	return nil
}

// SettingImageSafety is the system_setting key of the image safety setting.
const SettingImageSafety = "image_safety"

// Image safety setting bounds.
const (
	ImageSafetyDefaultMaxDimension = 768
	ImageSafetyDefaultMaxImages    = 8
)

// ImageSafetySettings chooses the vision classifier every image check uses
// (Child Safety always; a policy check unless it names its own).
type ImageSafetySettings struct {
	// ClassifierModelID is a catalog model with the decision classifier
	// role on a System One (vision) server. Empty = none: Child Safety
	// then refuses image generation for children with a clear message.
	ClassifierModelID string `json:"classifier_model_id"`
	// TimeoutMs bounds one classification. 0 = 30 s.
	TimeoutMs int `json:"timeout_ms,omitempty"`
	// MaxDimension: pictures are scaled down to fit this many pixels on
	// the long side (JPEG) before they are sent. 0 = 768.
	MaxDimension int `json:"max_dimension,omitempty"`
	// MaxImages is the most pictures one reply may carry and still be
	// checked; a reply with more fails the check. 0 = 8.
	MaxImages int `json:"max_images,omitempty"`

	// Video safety (video_safety.go). VideoClassifierModelID is a catalog
	// model that takes video input (capability input.video); empty = none.
	VideoClassifierModelID string `json:"video_classifier_model_id,omitempty"`
	// VideoTimeoutMs bounds one video classification. 0 = 120 s.
	VideoTimeoutMs int `json:"video_timeout_ms,omitempty"`
	// MaxVideoBytes is the largest video that is checked; a larger one
	// fails the check. 0 = 12 MiB (under Gemini's 20 MB inline request
	// once base64-encoded).
	MaxVideoBytes int64 `json:"max_video_bytes,omitempty"`
	// MaxVideoSeconds is the longest video that is checked (read from the
	// MP4 header when it has one). 0 = 60 s.
	MaxVideoSeconds int `json:"max_video_seconds,omitempty"`
	// ChildVideoRequireCheck: with a video classifier chosen, a child's
	// video is shown only once the classifier passed it (fail closed).
	// Off: findings still block, but a classifier that cannot answer lets
	// the video through. nil = on.
	ChildVideoRequireCheck *bool `json:"child_video_require_check,omitempty"`

	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// Normalize fills defaults and bounds.
func (s *ImageSafetySettings) Normalize() error {
	s.ClassifierModelID = strings.TrimSpace(s.ClassifierModelID)
	if s.TimeoutMs < 0 || s.TimeoutMs > ImageSafetyMaxTimeoutMs {
		return &ValidationError{Field: "timeout_ms", Message: fmt.Sprintf("timeout_ms must be between 0 and %d", ImageSafetyMaxTimeoutMs)}
	}
	if s.MaxDimension != 0 && (s.MaxDimension < 128 || s.MaxDimension > 2048) {
		return &ValidationError{Field: "max_dimension", Message: "max_dimension must be between 128 and 2048"}
	}
	if s.MaxImages < 0 || s.MaxImages > 32 {
		return &ValidationError{Field: "max_images", Message: "max_images must be between 0 and 32"}
	}
	s.VideoClassifierModelID = strings.TrimSpace(s.VideoClassifierModelID)
	if s.VideoTimeoutMs < 0 || s.VideoTimeoutMs > VideoSafetyMaxTimeoutMs {
		return &ValidationError{Field: "video_timeout_ms", Message: fmt.Sprintf("video_timeout_ms must be between 0 and %d", VideoSafetyMaxTimeoutMs)}
	}
	if s.MaxVideoBytes != 0 && (s.MaxVideoBytes < 1<<20 || s.MaxVideoBytes > VideoSafetyMaxBytes) {
		return &ValidationError{Field: "max_video_bytes", Message: fmt.Sprintf("max_video_bytes must be between %d and %d", 1<<20, VideoSafetyMaxBytes)}
	}
	if s.MaxVideoSeconds < 0 || s.MaxVideoSeconds > VideoSafetyMaxSeconds {
		return &ValidationError{Field: "max_video_seconds", Message: fmt.Sprintf("max_video_seconds must be between 0 and %d", VideoSafetyMaxSeconds)}
	}
	return nil
}

// Timeout is the effective per-call timeout.
func (s ImageSafetySettings) Timeout() time.Duration {
	if s.TimeoutMs <= 0 {
		return ImageSafetyDefaultTimeoutMs * time.Millisecond
	}
	return time.Duration(s.TimeoutMs) * time.Millisecond
}

// Dimension is the effective long-side pixel bound.
func (s ImageSafetySettings) Dimension() int {
	if s.MaxDimension <= 0 {
		return ImageSafetyDefaultMaxDimension
	}
	return s.MaxDimension
}

// Images is the effective per-reply image bound.
func (s ImageSafetySettings) Images() int {
	if s.MaxImages <= 0 {
		return ImageSafetyDefaultMaxImages
	}
	return s.MaxImages
}

// ImageSafety reads the setting (zero value when never set).
func (s *Store) ImageSafety(ctx context.Context) (ImageSafetySettings, error) {
	raw, updated, err := s.systemSetting(ctx, SettingImageSafety)
	if errors.Is(err, ErrNotFound) {
		return ImageSafetySettings{}, nil
	}
	if err != nil {
		return ImageSafetySettings{}, err
	}
	var out ImageSafetySettings
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return ImageSafetySettings{}, fmt.Errorf("decode %s setting: %w", SettingImageSafety, err)
	}
	out.UpdatedAt = updated
	return out, nil
}

// SetImageSafety stores the setting.
func (s *Store) SetImageSafety(ctx context.Context, in ImageSafetySettings) error {
	if err := in.Normalize(); err != nil {
		return err
	}
	in.UpdatedAt = time.Time{}
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return s.putSystemSetting(ctx, SettingImageSafety, string(raw))
}
