package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Media quotas on the proxy path (design: store/media_quota.go).
//
//   - Before the upstream is called, a media request reserves what it plans
//     to make (images asked for, seconds of video asked for or an estimate,
//     sound length estimated from the text) against the caller's media
//     quotas for that kind. A request that would pass a limit is refused
//     up front with policy.quota_exceeded (429, in the caller's API shape).
//   - When its usage event is written, the event records what it actually
//     made (images returned, the video's length, the sound's length when
//     Janus can read it) and the hold is released, so the actual amount
//     counts from then on.
//   - A video Janus runs as its own job keeps its hold until the job ends:
//     settled by the event that bills it, given back if it fails or is
//     cancelled (never billed).
//
// Speech Janus asks for itself (Read aloud, the sentences of a voice call, a
// voice sample) counts by its minutes and its cost. It is made in many small
// parts, which are no sound clips.
//
// Speech to text is its own kind ("transcription minutes"), not sound:
// transcribing a meeting is reading sound, not making it, and an admin who
// limits music and read-aloud should not cut off dictation by accident.

// Planning estimates for what a request does not say.
const (
	// soundCharsPerSecond: read-aloud speed (about 150 words a minute).
	soundCharsPerSecond = 15.0
	// musicPlanSeconds: one music clip (Lyria makes 30-second clips).
	musicPlanSeconds = 30
	// videoPlanSeconds: a video request that gives no length.
	videoPlanSeconds = 8
	// uploadBytesPerSecond: a compressed sound upload (about 128 kbit/s),
	// to estimate the length of a file that is not a WAV.
	uploadBytesPerSecond = 16_000
	// mediaHoldTTL bounds a sync request's hold should the replica stop
	// before releasing it; a video job's hold lasts the job's timeout.
	mediaHoldTTL = 30 * time.Minute
)

// mediaKindOf is the media kind a request makes ("" for none): pictures,
// a video job, read-aloud or music, transcription. Status polls and
// downloads make nothing; music is decided by the model.
func mediaKindOf(method, path string, modelNames ...string) string {
	if method != http.MethodPost {
		return ""
	}
	p := strings.TrimRight(path, "/")
	switch {
	case strings.HasSuffix(p, "/images/generations"), strings.HasSuffix(p, "/images/edits"), strings.HasSuffix(p, "/images/variations"):
		return store.MediaKindImage
	case isVideoPath(p):
		if strings.HasSuffix(p, "/content") || strings.HasSuffix(p, "/cancel") {
			return ""
		}
		return store.MediaKindVideo
	case strings.HasSuffix(p, "/audio/speech"):
		return store.MediaKindSound
	case strings.HasSuffix(p, "/audio/transcriptions"), strings.HasSuffix(p, "/audio/translations"):
		return store.MediaKindTranscription
	}
	for _, n := range modelNames {
		if n != "" && adapter.MusicModel(n) {
			return store.MediaKindSound
		}
	}
	return ""
}

// mediaPlan is what a media request plans to make, for the reservation:
// the measured request where Janus measured one, else an estimate.
func mediaPlan(kind string, measured *usage.UnitUse, bodyBytes int, rates usage.Rates) quota.Media {
	plan := quota.Media{Kind: kind, Count: 1}
	switch kind {
	case "":
		return quota.Media{}
	case store.MediaKindImage:
		if measured != nil && measured.Quantity >= 1 {
			plan.Count = int64(math.Ceil(measured.Quantity))
		}
	case store.MediaKindVideo:
		plan.Seconds = videoPlanSeconds
		if measured != nil && measured.Base == usage.LineVideoSecond && measured.Quantity > 0 {
			plan.Seconds = int64(math.Ceil(measured.Quantity))
		}
	case store.MediaKindSound:
		plan.Seconds = musicPlanSeconds
		if measured != nil && measured.Base == usage.LineCharacters {
			plan.Seconds = max(1, int64(math.Ceil(measured.Quantity/soundCharsPerSecond)))
		}
	case store.MediaKindTranscription:
		plan.Seconds = max(1, int64(bodyBytes/uploadBytesPerSecond))
		if measured != nil && measured.Base == usage.LineAudioMinute && measured.Quantity > 0 {
			plan.Seconds = max(1, int64(math.Ceil(measured.Quantity*60)))
		}
	}
	if measured != nil {
		if nano, _, _, ok := priceUse(rates, *measured); ok {
			plan.CostNano = nano
		} else if measured.Base == usage.LineCharacters {
			plan.CostNano, _, _, _ = audioTimeLine(rates, float64(plan.Seconds), usage.UnitUse{Attrs: measured.Attrs})
		}
	}
	request, _, _ := rates.RequestPrice(1, nil)
	plan.CostNano += request
	return plan
}

// modelRates is a model's rates in force: its rate card when it has one,
// else the model's own rates and price lines.
func (s *Server) modelRates(ctx context.Context, model *store.Model) usage.Rates {
	if card := s.cachedRateCard(ctx, model.ID); card.OK {
		return card.rates()
	}
	return usage.Rates{
		InNano: model.RateInNano, OutNano: model.RateOutNano, CachedNano: model.RateCachedNano,
		CacheWrite5mNano: model.RateCacheWrite5mNano, CacheWrite1hNano: model.RateCacheWrite1hNano,
		Lines: model.PriceLines(),
	}
}

// reserveMedia reserves a media request's plan against the caller's media
// quotas. It returns the refusal to send (nil = go ahead); on success the
// hold's name is on event.QuotaHoldRef. A quota that cannot be evaluated
// refuses (fail closed), like the other quota checks.
func (s *Server) reserveMedia(ctx context.Context, subject quota.Subject, modelID string, also []string, plan quota.Media, event *store.UsageEvent) *APIError {
	if plan.Kind == "" || s.Quota == nil || (subject.UserID == "" && subject.ServiceTokenID == "") {
		return nil
	}
	ref := "req:" + event.RequestID + ":" + store.NewID()
	d, err := s.Quota.Reserve(ctx, subject, modelID, plan, ref, mediaHoldTTL, also...)
	if err != nil {
		// Fail closed: a quota that cannot be checked refuses the request
		// (a retryable 503 while the database is unreachable).
		return s.lookupError(ctx, "media quota", err)
	}
	if !d.Allowed {
		event.QuotaViolated = true
		if d.Breached != nil && d.Breached.Quota != nil {
			s.Metrics.QuotaBreaches.WithLabelValues(d.Breached.Quota.Metric, d.Breached.Quota.SubjectType).Inc()
			return ErrQuotaExceeded(mediaQuotaMessage(d.Breached, d.Asked)).WithReset(d.Breached.ResetAt)
		}
		return ErrQuotaExceeded("A media limit was reached.")
	}
	event.QuotaHoldRef = ref
	return nil
}

// releaseMediaHold gives back a request's media quota hold when nothing
// took it over (the usage event writer or a video job).
func (s *Server) releaseMediaHold(ctx context.Context, event *store.UsageEvent) {
	if event.QuotaHoldRef == "" || s.Quota == nil {
		return
	}
	ref := event.QuotaHoldRef
	event.QuotaHoldRef = ""
	if err := s.Quota.Release(context.WithoutCancel(ctx), ref); err != nil {
		s.Logger.WarnContext(ctx, "release media quota hold (it expires on its own)", "error", err.Error(), "request_id", event.RequestID)
	}
}

// stampMediaUse records on a finished request's usage event what media it
// made, for the media quotas: a failed request, a poll or a download made
// nothing (a provider job's result can still carry its spend).
func stampMediaUse(event *store.UsageEvent) {
	if event.HTTPStatus < 200 || event.HTTPStatus >= 300 {
		return
	}
	kind := mediaKindOf(event.HTTPMethod, event.EndpointPath, event.ModelName, event.RequestedModelName)
	if kind == "" {
		if isVideoPath(strings.TrimRight(event.EndpointPath, "/")) {
			// A video poll or result: no video made here, but a provider
			// that bills on the result (xAI) reports the spend on it.
			event.MediaKind = store.MediaKindVideo
		}
		return
	}
	event.MediaKind = kind
	m := event.Measured
	switch kind {
	case store.MediaKindImage:
		if m != nil && m.Base == usage.LineImage && m.Quantity > 0 {
			event.MediaCount = int64(math.Round(m.Quantity))
		}
	case store.MediaKindVideo:
		if event.MediaJobStarted || event.StatusCheck {
			return // counted by the event that bills the finished job
		}
		event.MediaCount = 1
		if m != nil && m.Base == usage.LineVideoSecond {
			event.MediaSeconds = m.Quantity
		}
	case store.MediaKindSound:
		if event.MusicReply {
			// What the music model made: no track (and no seconds) when
			// the provider blocked the prompt.
			event.MediaCount = int64(event.MusicTracks)
			switch {
			case event.MusicTracks == 0:
				event.MediaSeconds = 0
			case event.SoundSeconds > 0:
				event.MediaSeconds = event.SoundSeconds
			default:
				event.MediaSeconds = float64(musicPlanSeconds * event.MusicTracks)
			}
			return
		}
		event.MediaCount = 1
		if event.SpokenPart {
			event.MediaCount = 0 // a part of a text that is read, no clip
		}
		switch {
		case event.SoundSeconds > 0:
			event.MediaSeconds = event.SoundSeconds
		case m != nil && m.Base == usage.LineCharacters:
			event.MediaSeconds = math.Ceil(m.Quantity / soundCharsPerSecond)
		default:
			event.MediaSeconds = musicPlanSeconds
		}
	case store.MediaKindTranscription:
		event.MediaCount = 1
		if m != nil && m.Base == usage.LineAudioMinute {
			event.MediaSeconds = m.Quantity * 60
		}
	}
}

// mediaDelta is what an event made, for quota.Record.
func mediaDelta(event *store.UsageEvent) quota.Media {
	if event.MediaKind == "" {
		return quota.Media{}
	}
	return quota.Media{Kind: event.MediaKind, Count: event.MediaCount,
		Seconds: int64(math.Round(event.MediaSeconds)), CostNano: event.CostNano}
}

// replySound is the length of the sound a buffered reply carries: the body
// of /audio/speech, or a chat reply's message.audio (music), and for a chat
// reply the number of tracks in it (0 when the provider blocked the prompt
// and sent none). seconds is 0 when Janus cannot read the format.
func replySound(path string, payload []byte) (seconds float64, tracks int) {
	p := strings.TrimRight(path, "/")
	if strings.HasSuffix(p, "/audio/speech") {
		return audioSeconds(payload), 0
	}
	if !strings.HasSuffix(p, "/chat/completions") || !strings.Contains(string(payload[:min(len(payload), 1<<20)]), `"audio"`) {
		return 0, 0
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Audio struct {
					Data string `json:"data"`
				} `json:"audio"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(payload, &resp) != nil {
		return 0, 0
	}
	for _, c := range resp.Choices {
		if c.Message.Audio.Data == "" {
			continue
		}
		tracks++
		if data, err := base64.StdEncoding.DecodeString(c.Message.Audio.Data); err == nil {
			seconds += audioSeconds(data)
		}
	}
	return seconds, tracks
}

// musicItemKind is the price_item_nanousd kind a music track is priced by
// (price_item_nanousd@kind=song).
const musicItemKind = "song"

// meterMusic records a music model's reply by what it made. Google bills
// Lyria per song, not per token: the reply's usage carries the prompt's
// tokens only, so pricing those recorded every track as a silent $0
// "reported by the provider". Each track is one item of kind song, priced
// by the model's price_item_nanousd@kind=song line; without that line the
// reply is recorded as measured and unpriced (on the System metering tile
// as a missing price). A reply without a track (Google's filter blocked the
// prompt) made nothing and is not billable. The prompt's reported tokens
// stay on the row; a cost the provider quoted is kept.
func (s *Server) meterMusic(event *store.UsageEvent, rates usage.Rates) {
	if !event.MusicReply {
		return
	}
	switch event.AccountingMode {
	case usage.AccountingUpstreamCost, usage.AccountingNone:
		return
	}
	m := &usage.UnitUse{Base: usage.LineItem, Quantity: float64(event.MusicTracks),
		Attrs: map[string]string{usage.CondKind: musicItemKind}, Source: usage.MeasureResponse}
	event.Measured = m
	event.CostNano, event.BilledLine = 0, ""
	event.BilledUnit, event.BilledQuantity = m.Unit(), m.Quantity
	if event.MusicTracks == 0 {
		event.AccountingMode = usage.AccountingNone
		return
	}
	if nano, key, ok := rates.PriceUnit(m.WithConditions(event.BillingConditions)); ok {
		event.AccountingMode = usage.AccountingMeasured
		event.BilledLine = key
		if !s.Config.LocalOnly {
			event.CostNano = nano
		}
		return
	}
	event.AccountingMode = usage.AccountingMeasuredUnpriced
	if s.Metrics != nil && s.Metrics.UnmeteredRequests != nil {
		s.Metrics.UnmeteredRequests.WithLabelValues(event.UpstreamID, event.ModelName, event.Modality).Inc()
	}
}

// audioSeconds is the length of a WAV or MP3 file, 0 for another format.
func audioSeconds(data []byte) float64 {
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
		return wavSeconds(data, strings.NewReader(""))
	}
	return mp3Seconds(data)
}

// MPEG audio Layer III bit rates (kbit/s; MPEG-2/2.5, MPEG-1) and sample
// rates by version (3 = MPEG-1, 2 = MPEG-2, 0 = MPEG-2.5).
var (
	mp3Bitrates = [2][15]int{
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320},
	}
	mp3SampleRates = map[uint32][3]int{3: {44100, 48000, 32000}, 2: {22050, 24000, 16000}, 0: {11025, 12000, 8000}}
)

// mp3Seconds adds up the MPEG audio frames of an MP3 file (after any ID3v2
// tag). Every frame says its own bit rate, so variable bit rate files are
// measured exactly. 0 when the data is not MPEG audio.
func mp3Seconds(data []byte) float64 {
	off := 0
	if len(data) >= 10 && string(data[0:3]) == "ID3" {
		size := int(data[6]&0x7f)<<21 | int(data[7]&0x7f)<<14 | int(data[8]&0x7f)<<7 | int(data[9]&0x7f)
		off = 10 + size
	}
	var secs float64
	frames := 0
	for off+4 <= len(data) {
		h := binary.BigEndian.Uint32(data[off : off+4])
		if h&0xFFE00000 != 0xFFE00000 {
			if frames == 0 {
				off++ // look for the first frame
				if off > 64<<10 {
					return 0
				}
				continue
			}
			break
		}
		version := (h >> 19) & 3 // 3 = MPEG1, 2 = MPEG2, 0 = MPEG2.5
		layer := (h >> 17) & 3   // 1 = Layer III
		brIdx := (h >> 12) & 0xF
		srIdx := (h >> 10) & 3
		pad := int((h >> 9) & 1)
		if version == 1 || layer != 1 || brIdx == 0 || brIdx == 15 || srIdx == 3 {
			if frames == 0 {
				off++
				continue
			}
			break
		}
		mpeg1 := version == 3
		idx := 0
		samples := 576.0
		coef := 72
		if mpeg1 {
			idx, samples, coef = 1, 1152, 144
		}
		br := mp3Bitrates[idx][brIdx] * 1000
		sr := mp3SampleRates[version][srIdx]
		size := coef*br/sr + pad
		if size < 4 {
			break
		}
		secs += samples / float64(sr)
		frames++
		off += size
	}
	if frames < 2 {
		return 0
	}
	return math.Round(secs*100) / 100
}

// chatQuotaNote is a Chat media tool's result when a media quota refused
// the request: the limit in plain words, for the chat model to pass on.
// ok is false for any other failure.
func chatQuotaNote(code, msg, what string) (string, bool) {
	if code != CodeQuotaExceeded {
		return "", false
	}
	return "No " + what + " was made: the user has reached a usage limit set by their administrator. " +
		strings.TrimSpace(msg) + " Tell the user this in plain words, and do not try again in this reply.", true
}

// chatQuotaError is a media tool request a media quota refused.
type chatQuotaError struct{ msg string }

func (e chatQuotaError) Error() string { return e.msg }

// mediaQuotaMessage is the refusal for a media request that would pass a
// limit, in plain words: what it asked for and what is left.
func mediaQuotaMessage(st *quota.Status, asked int64) string {
	q := st.Quota
	window := quota.WindowLabel(q.Window)
	if quota.IsRolling(q.Window) {
		window = "in a " + window
	}
	limit := formatLimit(q.Metric, st.Limit) + " " + quota.MetricLabel(q.Metric) + " " + window
	reset := "It resets " + plainReset(st.ResetAt, quota.IsRolling(q.Window)) + "."
	left := max(0, st.Limit-st.Current)
	if asked <= 0 || left <= 0 {
		return fmt.Sprintf("You have reached your limit of %s. %s", limit, reset)
	}
	return fmt.Sprintf("This request needs %s, but only %s %s left of your limit of %s. Ask for less, or wait. %s",
		mediaAmount(q.Metric, asked), mediaAmount(q.Metric, left), isAre(q.Metric, left), limit, reset)
}

// plainReset says when a limit frees up, in words a person reads.
func plainReset(at time.Time, rolling bool) string {
	when := at.UTC().Format("Jan 2 at 15:04 UTC")
	if rolling {
		return "gradually as older use ages out, fully by " + when
	}
	return "on " + when
}

// mediaAmount renders an amount of a media metric with its unit.
func mediaAmount(metric string, v int64) string {
	kind, measure, _ := store.MediaMetric(metric)
	switch measure {
	case store.MediaMeasureCost:
		return fmt.Sprintf("about $%.2f", usage.USD(v))
	case store.MediaMeasureTime:
		if v < 120 {
			return plural(v, "second", "seconds")
		}
		return strconv.FormatFloat(math.Round(float64(v)/6)/10, 'f', -1, 64) + " minutes"
	}
	switch kind {
	case store.MediaKindImage:
		return plural(v, "image", "images")
	case store.MediaKindVideo:
		return plural(v, "video", "videos")
	default:
		return plural(v, "sound clip", "sound clips")
	}
}

func isAre(metric string, v int64) string {
	_, measure, _ := store.MediaMetric(metric)
	if measure == store.MediaMeasureCost || (v == 1 && measure == store.MediaMeasureCount) {
		return "is"
	}
	return "are"
}

func plural(v int64, one, many string) string {
	if v == 1 {
		return "1 " + one
	}
	return strconv.FormatInt(v, 10) + " " + many
}
