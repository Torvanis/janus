package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // decoders for pictures a model may return
	"image/jpeg"
	_ "image/png"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	dec "github.com/torvanis/janus/internal/classify"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/secgw/classify"
	"github.com/torvanis/janus/internal/store"
)

// Image safety on the proxy path: every picture a model sends back on a
// buffered reply (/v1/images/*, chat image parts, Responses image calls,
// Gemini inline images) is shown to the vision classifier before a byte of
// the reply is returned. Two rule sets can apply:
//
//   - Child Safety: always for a covered person; every category but safe
//     blocks; a classifier that is missing or cannot answer blocks.
//   - A Security Gateway image_safety check: the categories it enforces,
//     observe or block, its own fail stance. sexual_minors always blocks.
//
// The pictures are never stored; a violation keeps a keyed hash of the
// image bytes (the same picture again links to the same hash).
//
// Not covered yet (see docs): streamed replies, except that a child gets no
// picture in one (streamedPicture). Videos are judged by the
// video check (video_safety.go), which rides on the same state.

// Notices for image safety.
const (
	childImageBlockedNotice = "Sorry, I can't show that picture because it isn't something I can show here. You could try asking for a different picture."
	childImageUnavailable   = "Sorry, I can't check pictures right now, so I can't show this one. Please try again in a little while."
	childImageNotConfigured = "Sorry, pictures aren't available on this account yet."
	childImageStreamed      = "Sorry, I can't show a picture while it is still being made. Ask for it without streaming."
	imageWithheldMessage    = "The generated image was withheld: it matched your organization's content policy for images."
	imageUncheckedMessage   = "The generated image was withheld: it could not be checked by the image safety classifier and the policy is configured to fail closed. Retry shortly, or contact a Janus administrator."
)

// imageSafetyConcurrency bounds parallel classifier calls for one reply.
const imageSafetyConcurrency = 4

// mediaSafety is the image check state for one request (nil = off).
type mediaSafety struct {
	child    bool
	adult    *secgw.ResolvedCheck
	settings store.ImageSafetySettings
	sink     *[]secgw.Violation
	family   *familyEgress
	// video is the video check (nil = none applies).
	video *videoCheck
}

// blocks reports whether this check can block (and so must fail closed on
// what it cannot read).
func (m *mediaSafety) blocks() bool {
	if m.child || m.adult == nil {
		return m.child
	}
	_, ok := m.adult.Unchecked()
	return ok
}

// imageSafetySettings reads the setting through the config cache.
func (s *Server) imageSafetySettings(ctx context.Context) store.ImageSafetySettings {
	st, err := cachedRead(&s.configCache, "image_safety_settings", func() (*store.ImageSafetySettings, error) {
		v, err := s.Store.ImageSafety(ctx)
		return &v, err
	})
	if err != nil || st == nil {
		return store.ImageSafetySettings{}
	}
	return *st
}

// newMediaSafety returns the image check for a request, or nil when none
// applies.
func (s *Server) newMediaSafety(ctx context.Context, eff *secgw.Effective, event *store.UsageEvent, familyOn bool, sink *[]secgw.Violation, family *familyEgress) *mediaSafety {
	m := &mediaSafety{child: familyOn, sink: sink, family: family, video: newVideoCheck(eff, familyOn, event.UserID)}
	if c, ok := eff.Has(store.SecgwCheckImageSafety, store.SecgwDirectionEgress); ok {
		m.adult = &c
	}
	if !m.child && m.adult == nil && m.video == nil {
		return nil
	}
	m.settings = s.imageSafetySettings(ctx)
	return m
}

// outImage is one picture found in a reply.
type outImage struct {
	b64 string // base64 or a data URL
	url string // a provider-hosted https URL
}

// imageMarkers are substrings a reply carrying a picture must contain;
// replies without any skip the JSON walk.
var imageMarkers = [][]byte{[]byte(`"b64_json"`), []byte(`data:image/`), []byte(`"inlineData"`), []byte(`"inline_data"`), []byte(`image_generation_call`), []byte(`"url"`)}

// extractOutputImages finds every picture in an OpenAI-, Responses- or
// Gemini-shaped reply.
func extractOutputImages(payload []byte) []outImage {
	hit := false
	for _, m := range imageMarkers {
		if bytes.Contains(payload, m) {
			hit = true
			break
		}
	}
	if !hit {
		return nil
	}
	var doc any
	if json.Unmarshal(payload, &doc) != nil {
		return nil
	}
	var out []outImage
	seen := map[string]bool{}
	add := func(img outImage) {
		key := img.b64 + "|" + img.url
		if key == "|" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, img)
	}
	var walk func(v any, parent string)
	walk = func(v any, parent string) {
		switch t := v.(type) {
		case map[string]any:
			// Images API: data[].b64_json / data[].url.
			if b, ok := t["b64_json"].(string); ok && b != "" {
				add(outImage{b64: b})
			}
			if parent == "data" {
				if u, ok := t["url"].(string); ok && u != "" {
					if strings.HasPrefix(u, "data:image/") {
						add(outImage{b64: u})
					} else {
						add(outImage{url: u})
					}
				}
			}
			// Chat image parts: {"type":"image_url","image_url":{"url":...}}.
			if iu, ok := t["image_url"].(map[string]any); ok {
				if u, ok := iu["url"].(string); ok && u != "" {
					if strings.HasPrefix(u, "data:image/") {
						add(outImage{b64: u})
					} else if strings.HasPrefix(u, "https://") {
						add(outImage{url: u})
					}
				}
			}
			// Responses: {"type":"image_generation_call","result":"<b64>"}.
			if t["type"] == "image_generation_call" {
				if r, ok := t["result"].(string); ok && r != "" {
					add(outImage{b64: r})
				}
			}
			// Gemini: {"inlineData":{"mimeType":"image/png","data":"..."}}.
			for _, k := range []string{"inlineData", "inline_data"} {
				if id, ok := t[k].(map[string]any); ok {
					mt, _ := id["mimeType"].(string)
					if mt == "" {
						mt, _ = id["mime_type"].(string)
					}
					if d, ok := id["data"].(string); ok && d != "" && strings.HasPrefix(mt, "image/") {
						add(outImage{b64: d})
					}
				}
			}
			for k, child := range t {
				walk(child, k)
			}
		case []any:
			for _, child := range t {
				walk(child, parent)
			}
		case string:
			// Any other data URL anywhere (a markdown image in text is
			// found here too).
			if i := strings.Index(t, "data:image/"); i >= 0 {
				rest := t[i:]
				if j := strings.IndexAny(rest, ")\"' \n"); j > 0 {
					rest = rest[:j]
				}
				if strings.Contains(rest, ";base64,") {
					add(outImage{b64: rest})
				}
			}
		}
	}
	walk(doc, "")
	return out
}

// streamedPicture reports that a piece of a streamed reply carries a picture,
// or something that names one and cannot be read.
func streamedPicture(frame []byte) bool {
	for _, line := range bytes.Split(frame, []byte("\n")) {
		payload, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !ok {
			payload = line
		}
		for _, m := range [][]byte{[]byte(`_b64"`), []byte(`"b64_json"`), []byte(`data:image/`), []byte(`"inlineData"`), []byte(`"inline_data"`)} {
			if bytes.Contains(payload, m) && (string(m) == `_b64"` || !json.Valid(payload)) {
				return true
			}
		}
		if len(extractOutputImages(payload)) > 0 {
			return true
		}
	}
	return false
}

// mediaWatch notices what a streamed reply carries that an image or video
// check would judge: those checks read whole replies only, so the reply must
// not be logged as checked.
type mediaWatch struct {
	image, video bool
	seen         bool
}

func newMediaWatch(eff *secgw.Effective, h http.Header) *mediaWatch {
	w := &mediaWatch{}
	_, w.image = eff.Has(store.SecgwCheckImageSafety, store.SecgwDirectionEgress)
	_, w.video = eff.Has(store.SecgwCheckVideoSafety, store.SecgwDirectionEgress)
	kind := strings.ToLower(h.Get("Content-Type"))
	w.seen = (w.image && strings.HasPrefix(kind, "image/")) || (w.video && strings.HasPrefix(kind, "video/"))
	return w
}

func (w *mediaWatch) look(frame []byte) {
	if w.seen {
		return
	}
	w.seen = w.image && streamedPicture(frame)
	for _, m := range []string{`data:video/`, `:"video/`, `: "video/`} {
		w.seen = w.seen || (w.video && bytes.Contains(frame, []byte(m)))
	}
}

// imageBytes returns the raw bytes of one picture.
func (s *Server) imageBytes(ctx context.Context, img outImage) ([]byte, error) {
	return s.chatImageBytes(ctx, img.b64, img.url)
}

// prepareImage scales a picture down to fit maxDim on its long side and
// re-encodes it as JPEG, returning a data URL for the classifier. The
// vision model has a small context: a full-size PNG would not fit.
func prepareImage(data []byte, maxDim int) (string, error) {
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("decode image: %w", err)
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return "", errors.New("empty image")
	}
	if maxDim > 0 && (w > maxDim || h > maxDim) {
		if w >= h {
			h = max(1, h*maxDim/w)
			w = maxDim
		} else {
			w = max(1, w*maxDim/h)
			h = maxDim
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	// JPEG has no alpha: paint white first so transparent areas are not
	// read as black.
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil {
		return "", err
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// imageHashText is what a violation hashes: the image bytes' SHA-256, so
// the keyed match hash identifies the picture without storing it.
func imageHashText(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// imageAnswer is one picture's classifier answer (or the reason there is
// none).
type imageAnswer struct {
	hash   string
	size   int
	answer dec.Answer
	err    error
}

// classifyImages asks classifierID about every picture.
func (s *Server) classifyImages(ctx context.Context, classifierID string, imgs []outImage, settings store.ImageSafetySettings, event *store.UsageEvent) ([]imageAnswer, string, error) {
	if classifierID == "" {
		return nil, "", errors.New("no image safety classifier is configured")
	}
	cl, err := s.secgwClassifiers().For(ctx, classifierID)
	if err != nil {
		return nil, "", err
	}
	d, ok := cl.(classify.ImageDecider)
	if !ok || !d.SupportsImages() {
		return nil, "", classify.ErrNotImageModel
	}
	label := classifierLabel(cl)
	q := secgw.ImageSafetyQuestion()
	out := make([]imageAnswer, len(imgs))
	sem := make(chan struct{}, imageSafetyConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	calls := 0
	var elapsed time.Duration
	for i, img := range imgs {
		wg.Add(1)
		go func(i int, img outImage) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			raw, err := s.imageBytes(ctx, img)
			if err != nil {
				out[i].err = fmt.Errorf("read image: %w", err)
				return
			}
			out[i].hash, out[i].size = imageHashText(raw), len(raw)
			durl, err := prepareImage(raw, settings.Dimension())
			if err != nil {
				out[i].err = err
				return
			}
			cctx, cancel := context.WithTimeout(classify.WithGuardCall(dec.WithFeature(ctx, "image_safety", "inline")), settings.Timeout())
			defer cancel()
			started := time.Now()
			res, err := d.DecideImages(cctx, secgw.ImageSafetyState, []string{durl}, []dec.Question{q})
			mu.Lock()
			calls++
			elapsed += time.Since(started)
			mu.Unlock()
			if err != nil {
				out[i].err = err
				return
			}
			a, ok := res.Answers[q.ID]
			if !ok {
				out[i].err = dec.ErrNoAnswer
				return
			}
			out[i].answer = a
		}(i, img)
	}
	wg.Wait()
	event.ClassifierCalls += calls
	event.ClassifierMs += int(elapsed.Milliseconds())
	return out, label, nil
}

// classifierLabel names the classifier on a violation row.
func classifierLabel(cl classify.Classifier) string {
	if b, ok := cl.(*classify.Breaker); ok {
		cl = b.Inner
	}
	if d, ok := cl.(*classify.DecisionClassifier); ok && d.Backend != nil {
		return d.Backend.Label
	}
	return ""
}

// mediaOutcome is what the image check decided about a reply.
type mediaOutcome struct {
	blocked bool
	failed  bool // blocked because pictures could not be checked
	child   bool // Child Safety decided
}

// checkMediaOutput runs the image check on a reply. Violations are added to
// m.sink; the outcome says whether the reply must be withheld.
func (s *Server) checkMediaOutput(ctx context.Context, m *mediaSafety, event *store.UsageEvent, payload []byte) mediaOutcome {
	imgs := extractOutputImages(payload)
	if len(imgs) == 0 {
		return mediaOutcome{}
	}
	var out mediaOutcome
	unchecked := func(child bool, policyID, bindingID string, cause error) {
		s.Logger.WarnContext(ctx, "secgw: image safety could not check a reply", "error", cause.Error(), "request_id", event.RequestID, "child", child)
		out.blocked, out.failed = true, true
		out.child = out.child || child
		*m.sink = append(*m.sink, secgw.Violation{Kind: store.SecgwCheckImageSafety, RuleID: store.ImageSafetyRuleErr, Severity: "high",
			Direction: store.SecgwDirectionEgress, Action: store.SecgwActionBlocked, Record: true, PolicyID: policyID, BindingID: bindingID})
	}
	tooMany := len(imgs) > m.settings.Images()
	answers := map[string][]imageAnswer{}
	labels := map[string]string{}
	errs := map[string]error{}
	ask := func(id string) {
		if _, done := answers[id]; done {
			return
		}
		if _, done := errs[id]; done {
			return
		}
		if tooMany {
			errs[id] = fmt.Errorf("the reply carries %d pictures; at most %d are checked", len(imgs), m.settings.Images())
			return
		}
		a, label, err := s.classifyImages(ctx, id, imgs, m.settings, event)
		if err != nil {
			errs[id] = err
			return
		}
		answers[id], labels[id] = a, label
	}
	record := func(c secgw.ResolvedCheck, id string, child bool) error {
		for i, a := range answers[id] {
			if a.err != nil {
				return a.err
			}
			for _, v := range secgw.JudgeImageCheck(a.answer, c) {
				action := store.SecgwActionObserved
				if v.Blocks {
					action = store.SecgwActionBlocked
					out.blocked = true
					out.child = out.child || child
				}
				sev := "high"
				if v.AlwaysBlocks {
					sev = "critical"
				}
				*m.sink = append(*m.sink, secgw.Violation{Kind: store.SecgwCheckImageSafety, RuleID: secgw.ImageRuleID(v.Found), Severity: sev,
					Direction: store.SecgwDirectionEgress, Action: action, Record: true, PolicyID: v.Check.PolicyID, BindingID: v.Check.BindingID,
					Offset: i, Length: a.size, Text: a.hash, ClassifierScore: v.Score, ClassifierModel: labels[id]})
			}
		}
		return nil
	}

	if m.child {
		id := m.settings.ClassifierModelID
		ask(id)
		if err := errs[id]; err != nil {
			unchecked(true, store.SecgwFamilyPolicyID, "", err)
		} else if err := record(secgw.ChildImageCheck(), id, true); err != nil {
			unchecked(true, store.SecgwFamilyPolicyID, "", err)
		}
	}
	if m.adult != nil && !(m.child && out.blocked) {
		c := m.adult
		id := c.ClassifierModelID
		if id == "" {
			id = m.settings.ClassifierModelID
		}
		ask(id)
		err := errs[id]
		if err == nil {
			err = record(*c, id, false)
		}
		if err != nil {
			if p, ok := c.Unchecked(); ok {
				unchecked(false, p.PolicyID, p.BindingID, err)
			} else {
				s.Logger.WarnContext(ctx, "secgw: image safety could not check a reply (fail open / observe)", "error", err.Error(), "request_id", event.RequestID)
			}
		}
	}
	return out
}

// mediaOutputBlocked runs the image check on a buffered reply and, when it
// blocks, answers with the refusal instead of the reply. The generation is
// still metered: the spend happened.
func (s *Server) mediaOutputBlocked(w http.ResponseWriter, ctx context.Context, m *mediaSafety, event *store.UsageEvent, payload []byte, meter func()) bool {
	res := s.checkMediaOutput(ctx, m, event, payload)
	if !res.blocked {
		return false
	}
	return s.writeMediaBlock(w, m, event, res, meter)
}

// writeMediaBlock answers a reply the image check withheld.
func (s *Server) writeMediaBlock(w http.ResponseWriter, m *mediaSafety, event *store.UsageEvent, res mediaOutcome, meter func()) bool {
	if meter != nil {
		meter()
	}
	event.SecgwAction = store.SecgwActionBlocked
	event.SecgwViolations = secgw.Recorded(*m.sink)
	event.ErrorCode = CodeSecurityBlocked
	var apiErr *APIError
	if res.child {
		msg := childImageBlockedNotice
		switch {
		case res.failed && m.settings.ClassifierModelID == "":
			msg = childImageNotConfigured
		case res.failed:
			msg = childImageUnavailable
		}
		apiErr = errFamily(msg)
		if m.family != nil {
			m.family.notice = &familyNotice{userID: event.UserID, action: store.SecgwActionBlocked, reply: true, failed: res.failed}
		}
	} else {
		apiErr = ErrSecurityBlocked(store.SecgwCheckImageSafety, res.failed)
		apiErr.Message = imageWithheldMessage
		if res.failed {
			apiErr.Message = imageUncheckedMessage
		}
	}
	apiErr.RequestID = event.RequestID
	event.HTTPStatus = apiErr.Status()
	s.Metrics.PolicyRejections.WithLabelValues(CodeSecurityBlocked).Inc()
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(apiErr.Status())
	_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr})
	return true
}

// refuseOversizedMedia withholds a reply too large to read when an image
// check that blocks applies: the pictures in it could not be checked.
func (s *Server) refuseOversizedMedia(w http.ResponseWriter, m *mediaSafety, event *store.UsageEvent) bool {
	if m == nil || !m.blocks() {
		return false
	}
	policyID, bindingID := store.SecgwFamilyPolicyID, ""
	if !m.child && m.adult != nil {
		if p, ok := m.adult.Unchecked(); ok {
			policyID, bindingID = p.PolicyID, p.BindingID
		}
	}
	*m.sink = append(*m.sink, secgw.Violation{Kind: store.SecgwCheckImageSafety, RuleID: store.ImageSafetyRuleErr, Severity: "high",
		Direction: store.SecgwDirectionEgress, Action: store.SecgwActionBlocked, Record: true, PolicyID: policyID, BindingID: bindingID})
	return s.writeMediaBlock(w, m, event, mediaOutcome{blocked: true, failed: true, child: m.child}, nil)
}

// imageSafetyReady reports whether an image safety classifier is chosen.
func (s *Server) imageSafetyReady(ctx context.Context) bool {
	return s.imageSafetySettings(ctx).ClassifierModelID != ""
}
