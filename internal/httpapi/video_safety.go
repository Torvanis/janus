package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	dec "github.com/torvanis/janus/internal/classify"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Video safety: every video a model makes is judged by a video-capable
// model before anyone gets it.
//
//   - Janus media jobs (self-hosted engines, ComfyUI): the check that
//     applied when the job was created travels with the job; when the
//     engine finishes, Janus downloads the clip and judges it before it is
//     kept or linked. A blocked job ends failed (policy.security_blocked,
//     param video_safety) and is still billed: the generation happened.
//   - Provider videos relayed by the proxy (/v1/videos/{id}/content bytes,
//     and replies that carry the provider's own video link): judged in
//     relayBuffered before a byte is returned.
//   - Chat's create_video goes through the proxy, so both apply to it.
//
// The classifier is any catalog model whose input.video capability is true
// (store.ImageSafetySettings.VideoClassifierModelID, or a policy check's
// own). The clip goes as an OpenAI video_url data URL through the model's
// own upstream adapter, as Chat sends attached videos.

// Notices for video safety.
const (
	childVideoBlockedNotice = "Sorry, I can't show that video because it isn't something I can show here. You could try asking for a different video."
	childVideoUnavailable   = "Sorry, I can't check videos right now, so I can't show this one. Please try again in a little while."
	childVideoNotConfigured = "Sorry, videos aren't available on this account yet."
	videoWithheldMessage    = "The generated video was withheld: it matched your organization's content policy for videos."
	videoUncheckedMessage   = "The generated video was withheld: it could not be checked by the video safety classifier and the policy is configured to fail closed. Retry shortly, or contact a Janus administrator."
)

// videoSafetyParam is the error param of a video safety block.
const videoSafetyParam = string(store.SecgwCheckVideoSafety)

// childVideoUncheckedAllowed is Child Safety's stance on a child's video
// when no video classifier is chosen. Owner ruling: allowed, because the
// prompt is always checked first (familyIngress, fail closed). With a
// classifier chosen the output is judged as well, and "Require video check
// for children" decides whether an unreadable video is withheld.
func childVideoUncheckedAllowed() bool { return true }

// childVideoReady reports whether a child whose age range allows video may
// make one right now.
func (s *Server) childVideoReady(ctx context.Context) bool {
	return s.imageSafetySettings(ctx).VideoClassifierModelID != "" || childVideoUncheckedAllowed()
}

// videoCheck is the video check that applies to one request. It is kept on
// a Janus media job (JSON), so the check that applied when the job was
// created runs when it finishes.
type videoCheck struct {
	Child  bool              `json:"child,omitempty"`
	UserID string            `json:"user_id,omitempty"`
	Adult  *videoAdultPolicy `json:"adult,omitempty"`
}

// videoAdultPolicy is the policy check part of a videoCheck.
type videoAdultPolicy struct {
	PolicyID          string          `json:"policy_id"`
	BindingID         string          `json:"binding_id,omitempty"`
	Mode              string          `json:"mode"`
	Fail              string          `json:"fail"`
	ClassifierModelID string          `json:"classifier_model_id,omitempty"`
	Options           json.RawMessage `json:"options,omitempty"`
	// Parts are the policies' own checks when several are combined.
	Parts []*videoAdultPolicy `json:"parts,omitempty"`
}

func newVideoAdultPolicy(c secgw.ResolvedCheck) *videoAdultPolicy {
	p := &videoAdultPolicy{PolicyID: c.PolicyID, BindingID: c.BindingID, Mode: c.Mode, Fail: c.Fail,
		ClassifierModelID: c.ClassifierModelID, Options: c.Options}
	for _, part := range c.Parts {
		p.Parts = append(p.Parts, newVideoAdultPolicy(part))
	}
	return p
}

// check is p as the policy check it was made from.
func (p *videoAdultPolicy) check() secgw.ResolvedCheck {
	c := secgw.ResolvedCheck{PolicyID: p.PolicyID, BindingID: p.BindingID,
		SecgwCheck: store.SecgwCheck{Kind: store.SecgwCheckVideoSafety, Enabled: true, Mode: p.Mode, Fail: p.Fail, ClassifierModelID: p.ClassifierModelID, Options: p.Options}}
	for _, part := range p.Parts {
		c.Parts = append(c.Parts, part.check())
	}
	return c
}

func (p *videoAdultPolicy) blocks() bool {
	if p == nil {
		return false
	}
	_, ok := p.check().Unchecked()
	return ok
}

// newVideoCheck returns the video check for a request, or nil when none
// applies.
func newVideoCheck(eff *secgw.Effective, familyOn bool, userID string) *videoCheck {
	vc := &videoCheck{Child: familyOn}
	if familyOn {
		vc.UserID = userID
	}
	if c, ok := eff.Has(store.SecgwCheckVideoSafety, store.SecgwDirectionEgress); ok {
		vc.Adult = newVideoAdultPolicy(c)
	}
	if !vc.Child && vc.Adult == nil {
		return nil
	}
	return vc
}

// childFailClosed reports whether a child's video that could not be
// checked is withheld.
func childVideoFailClosed(st store.ImageSafetySettings) bool {
	if st.VideoClassifierModelID == "" {
		return !childVideoUncheckedAllowed()
	}
	return st.ChildVideoRequired()
}

// blocks reports whether the check can withhold a video it cannot read.
func (vc *videoCheck) blocks(st store.ImageSafetySettings) bool {
	return vc != nil && ((vc.Child && childVideoFailClosed(st)) || vc.Adult.blocks())
}

// videoOutcome is what the video check decided.
type videoOutcome struct {
	blocked bool
	failed  bool // blocked because the video could not be checked
	child   bool // Child Safety decided
	checked bool // a classifier answered
}

// videoAnswer is the classifier's answer about one video.
type videoAnswer struct {
	answer dec.Answer
	label  string
	err    error
}

// sniffVideo reports a video body and its MIME type: by the declared
// Content-Type, else by its magic bytes (MP4/MOV ftyp, WebM/Matroska).
func sniffVideo(contentType string, data []byte) (string, bool) {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if strings.HasPrefix(ct, "video/") {
		return ct, true
	}
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		if string(data[8:10]) == "qt" {
			return "video/quicktime", true
		}
		return "video/mp4", true
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte{0x1A, 0x45, 0xDF, 0xA3}) {
		return "video/webm", true
	}
	return "", false
}

// classifyVideo asks modelID about one video.
func (s *Server) classifyVideo(ctx context.Context, modelID string, data []byte, mime string, st store.ImageSafetySettings, requestID string) videoAnswer {
	if modelID == "" {
		return videoAnswer{err: errors.New("no video safety classifier is configured")}
	}
	if int64(len(data)) > st.VideoBytes() {
		return videoAnswer{err: fmt.Errorf("the video is %d bytes; at most %d are checked", len(data), st.VideoBytes())}
	}
	if d, ok := store.MP4Duration(data); ok && d > time.Duration(st.VideoSeconds())*time.Second {
		return videoAnswer{err: fmt.Errorf("the video is %.0f s long; at most %d s are checked", d.Seconds(), st.VideoSeconds())}
	}
	model, err := s.Store.ModelByID(ctx, modelID)
	if err != nil {
		return videoAnswer{err: fmt.Errorf("video classifier: %w", err)}
	}
	if takes, known := model.CapabilityProfile().Bool(adapter.CapInVideo); !known || !takes {
		return videoAnswer{err: fmt.Errorf("video classifier %s does not take video input", model.PublicName())}
	}
	up, err := s.cachedUpstreamByID(ctx, model.UpstreamID)
	if err != nil {
		return videoAnswer{err: fmt.Errorf("video classifier upstream: %w", err)}
	}
	if !up.Enabled {
		return videoAnswer{err: errors.New("the video classifier's upstream is disabled")}
	}
	provider, err := adapter.Get(up.AdapterType)
	if err != nil {
		return videoAnswer{err: err}
	}
	key, err := s.Cipher.Decrypt(up.EncryptedKey())
	if err != nil {
		return videoAnswer{err: errors.New("video classifier: the upstream key could not be read")}
	}
	label := up.Name + " / " + model.PublicName()
	if mime == "" {
		mime = "video/mp4"
	}
	q := secgw.VideoSafetyQuestion()
	durl := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
	body, err := dec.VideoRequestBody(model.Name, secgw.VideoSafetyState, q, durl, true)
	if err != nil {
		return videoAnswer{label: label, err: err}
	}
	cctx, cancel := context.WithTimeout(dec.WithFeature(ctx, "video_safety", "inline"), st.VideoTimeout())
	defer cancel()
	send := s.classifierChatCall(provider, adapter.Upstream{ID: up.ID, Name: up.Name, BaseURL: up.BaseURL, APIKey: key, AdapterType: up.AdapterType}, model.Name)
	started := time.Now()
	var raw []byte
	var u dec.Usage
	for attempt := 0; ; attempt++ {
		out, used, refusal, err := send(cctx, body)
		if err == nil {
			raw, u = out, used
			break
		}
		if refusal != nil && attempt < 3 {
			// A refused parameter (max_tokens on a reasoning model, a
			// fixed temperature) is fixed and resent; an engine without
			// structured output is asked again without it.
			if fixed, ok := adjustRefusedParam(body, refusal); ok {
				body = fixed
				continue
			}
			if fixed, ok := dropResponseFormat(body); ok {
				body = fixed
				continue
			}
		}
		s.meterVideoClassifier(ctx, model, up, requestID, time.Since(started), len(data), dec.Usage{}, err)
		return videoAnswer{label: label, err: err}
	}
	ans, _, perr := dec.ParseVideoAnswer(raw, q)
	s.meterVideoClassifier(ctx, model, up, requestID, time.Since(started), len(data), u, perr)
	return videoAnswer{answer: ans, label: label, err: perr}
}

// dropResponseFormat removes response_format from a chat body (false when
// it had none).
func dropResponseFormat(body []byte) ([]byte, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return nil, false
	}
	if _, ok := m["response_format"]; !ok {
		return nil, false
	}
	delete(m, "response_format")
	out, err := json.Marshal(m)
	return out, err == nil
}

// meterVideoClassifier writes the usage event of one video classification
// Janus made for itself: Security Gateway cost, on the caller's request.
func (s *Server) meterVideoClassifier(ctx context.Context, model *store.Model, up *store.Upstream, requestID string, elapsed time.Duration, size int, u dec.Usage, callErr error) {
	event := &store.UsageEvent{
		ModelID: model.ID, ModelName: model.PublicName(), UpstreamID: up.ID,
		HTTPMethod: http.MethodPost, Modality: "classification", EndpointPath: "/internal/secgw/video_safety",
		ClientApp: store.InternalClientApp, RequestBytes: int64(size),
		LatencyMs: int(elapsed.Milliseconds()), UpstreamMs: int(elapsed.Milliseconds()),
		RequestID: truncate(requestID, maxRequestIDLen), HTTPStatus: http.StatusOK, AccountingMode: usage.AccountingNone,
	}
	if callErr != nil {
		event.HTTPStatus = http.StatusBadGateway
		event.ErrorCode = CodeUpstreamDown
	}
	event.TokensIn, event.TokensOut, event.TokensCached = u.TokensIn, u.TokensOut, u.TokensCached
	// An answer that could not be read was paid for all the same.
	if u.TokensIn > 0 || u.TokensOut > 0 || u.CostReported || (callErr == nil && s.classifierCallPriced(ctx, model, u)) {
		call := decisionCallFromUsage(u, 1)
		call.LongPrompt = true
		event.CostNano, event.AccountingMode = s.decisionCost(ctx, model, call)
		event.EstimatedCostNano = s.decisionEstimate(ctx, model, call, event.AccountingMode)
		event.CostStatus = s.decisionCostStatus(ctx, model, call, event.CostNano)
	}
	s.writeRun(ctx, event, "secgw: write video classifier usage event")
}

// judgeVideo runs the video check on one clip. Violations go to sink.
// incomplete marks a clip that could not be read whole (it is never
// classified: what was not seen cannot pass).
func (s *Server) judgeVideo(ctx context.Context, vc *videoCheck, st store.ImageSafetySettings, data []byte, mime string, incomplete bool, requestID string, sink *[]secgw.Violation) videoOutcome {
	var out videoOutcome
	if vc == nil {
		return out
	}
	hash := imageHashText(data)
	answers := map[string]videoAnswer{}
	ask := func(id string) videoAnswer {
		if a, ok := answers[id]; ok {
			return a
		}
		var a videoAnswer
		if incomplete {
			a.err = errors.New("the video is larger than Janus can read for checking")
		} else {
			a = s.classifyVideo(ctx, id, data, mime, st, requestID)
		}
		answers[id] = a
		return a
	}
	unchecked := func(child, block bool, policyID, bindingID string, cause error) {
		action := store.SecgwActionObserved
		if block {
			action = store.SecgwActionBlocked
			out.blocked, out.failed = true, true
			out.child = out.child || child
		}
		s.Logger.WarnContext(ctx, "secgw: video safety could not check a video", "error", cause.Error(), "request_id", requestID, "child", child, "action", action)
		*sink = append(*sink, secgw.Violation{Kind: store.SecgwCheckVideoSafety, RuleID: store.ImageSafetyRuleErr, Severity: "high",
			Direction: store.SecgwDirectionEgress, Action: action, Record: true, PolicyID: policyID, BindingID: bindingID,
			Length: len(data), Text: hash})
	}
	record := func(c secgw.ResolvedCheck, a videoAnswer, child bool) {
		out.checked = true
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
			*sink = append(*sink, secgw.Violation{Kind: store.SecgwCheckVideoSafety, RuleID: secgw.ImageRuleID(v.Found), Severity: sev,
				Direction: store.SecgwDirectionEgress, Action: action, Record: true, PolicyID: v.Check.PolicyID, BindingID: v.Check.BindingID,
				Length: len(data), Text: hash, ClassifierScore: v.Score, ClassifierModel: a.label})
		}
	}
	if vc.Child {
		id := st.VideoClassifierModelID
		failClosed := childVideoFailClosed(st)
		switch {
		case id == "" && failClosed:
			unchecked(true, true, store.SecgwFamilyPolicyID, "", errors.New("no video safety classifier is configured"))
		case id == "":
			// No classifier and the age range's prompt check is the rule.
		default:
			if a := ask(id); a.err != nil {
				unchecked(true, failClosed, store.SecgwFamilyPolicyID, "", a.err)
			} else {
				record(secgw.ChildImageCheck(), a, true)
			}
		}
	}
	if vc.Adult != nil && !(vc.Child && out.blocked) {
		p := vc.Adult
		id := p.ClassifierModelID
		if id == "" {
			id = st.VideoClassifierModelID
		}
		if a := ask(id); a.err != nil {
			if by, ok := p.check().Unchecked(); ok {
				unchecked(false, true, by.PolicyID, by.BindingID, a.err)
			} else {
				s.Logger.WarnContext(ctx, "secgw: video safety could not check a video (fail open / observe)", "error", a.err.Error(), "request_id", requestID)
			}
		} else {
			record(p.check(), a, false)
		}
	}
	return out
}

// videoBlockError is the error a withheld video is answered with.
func videoBlockError(res videoOutcome, st store.ImageSafetySettings) *APIError {
	if res.child {
		msg := childVideoBlockedNotice
		switch {
		case res.failed && st.VideoClassifierModelID == "":
			msg = childVideoNotConfigured
		case res.failed:
			msg = childVideoUnavailable
		}
		return errFamily(msg).WithParam(videoSafetyParam)
	}
	e := ErrSecurityBlocked(store.SecgwCheckVideoSafety, res.failed)
	e.Message = videoWithheldMessage
	if res.failed {
		e.Message = videoUncheckedMessage
	}
	return e
}

// --- proxy: provider videos ----------------------------------------------------------

// providerVideoURL is the provider-hosted link in a video job reply (xAI:
// {"video":{"url":"https://..."}}), or "".
func providerVideoURL(payload []byte) string {
	if !bytes.Contains(payload, []byte(`"video"`)) {
		return ""
	}
	var r struct {
		Video struct {
			URL string `json:"url"`
		} `json:"video"`
	}
	if json.Unmarshal(payload, &r) != nil || !strings.HasPrefix(r.Video.URL, "https://") {
		return ""
	}
	return r.Video.URL
}

// videoOutputBlocked runs the video check on a buffered reply: a video
// body (a provider's /content download), or a reply that links the
// provider's own copy. When it blocks it answers with the refusal.
func (s *Server) videoOutputBlocked(w http.ResponseWriter, ctx context.Context, m *mediaSafety, event *store.UsageEvent, header http.Header, payload []byte, meter func()) bool {
	vc := m.video
	if vc == nil {
		return false
	}
	st := m.settings
	mime, isVideo := sniffVideo(header.Get("Content-Type"), payload)
	data := payload
	if !isVideo {
		link := providerVideoURL(payload)
		if link == "" {
			return false
		}
		fetched, err := s.chatFetchMedia(ctx, link)
		if err != nil {
			res := s.judgeVideo(ctx, vc, st, nil, "", true, event.RequestID, m.sink)
			if !res.blocked {
				return false
			}
			return s.writeVideoBlock(w, m, event, res, meter)
		}
		data = fetched
		mime, _ = sniffVideo("", fetched)
	}
	res := s.judgeVideo(ctx, vc, st, data, mime, false, event.RequestID, m.sink)
	if !res.blocked {
		return false
	}
	return s.writeVideoBlock(w, m, event, res, meter)
}

// writeVideoBlock answers a reply the video check withheld.
func (s *Server) writeVideoBlock(w http.ResponseWriter, m *mediaSafety, event *store.UsageEvent, res videoOutcome, meter func()) bool {
	if meter != nil {
		meter()
	}
	event.SecgwAction = store.SecgwActionBlocked
	event.SecgwViolations = secgw.Recorded(*m.sink)
	event.ErrorCode = CodeSecurityBlocked
	apiErr := videoBlockError(res, m.settings)
	if res.child && m.family != nil {
		m.family.notice = &familyNotice{userID: event.UserID, action: store.SecgwActionBlocked, reply: true, failed: res.failed}
	}
	apiErr.RequestID = event.RequestID
	event.HTTPStatus = apiErr.Status()
	s.Metrics.PolicyRejections.WithLabelValues(CodeSecurityBlocked).Inc()
	w.Header().Del("Content-Length")
	w.Header().Del("Content-Disposition")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(apiErr.Status())
	_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr})
	return true
}

// refuseOversizedVideo withholds a video too large to buffer when a video
// check that blocks applies.
func (s *Server) refuseOversizedVideo(w http.ResponseWriter, m *mediaSafety, event *store.UsageEvent, header http.Header, prefix []byte) bool {
	if m == nil || m.video == nil || !m.video.blocks(m.settings) {
		return false
	}
	if _, ok := sniffVideo(header.Get("Content-Type"), prefix); !ok {
		return false
	}
	res := s.judgeVideo(context.Background(), m.video, m.settings, prefix, "", true, event.RequestID, m.sink)
	if !res.blocked {
		return false
	}
	return s.writeVideoBlock(w, m, event, res, nil)
}
