package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// voiceStep marks an in-process request that is one step of a voice call in
// Chat: a clip to write down, or a sentence to say (chat_voice_pipe.go). A
// reply read aloud is made of the same (chat_read_aloud.go). It is
// an ordinary request of the person, with these differences:
//
//   - the administrator chose the model for everyone's calls, so it needs no
//     grant (as the model that names chats);
//   - whether a child may use voice was decided for the call, and Child Safety
//     judges the words where the chat model gets and writes them;
//   - what is said is held against the checks that read text by themselves on
//     its way to the speech model. The ones that ask a model have read it;
//   - speech is passed on as it comes instead of when it is complete;
//   - a troubleshooting session records it without its sound (beginCapture).
type voiceStep struct {
	model  string
	callID string
	// granted: the person uses a model of their own, which needs a grant like
	// in any other request.
	granted bool
	// cut tells whoever waits for the answer that it broke off.
	cut func()
}

// plainSpeech reports whether an upstream of this type is sent speech requests
// as they are, over OpenAI's API: the engines people run themselves, and
// OpenAI. The other types translate, one whole answer at a time.
func plainSpeech(adapterType string) bool {
	return adapterType == "openai_compatible" || adapterType == "vlm"
}

const ctxVoiceStep ctxKey = "voice_step"

func voiceStepFrom(ctx context.Context) *voiceStep {
	v, _ := ctx.Value(ctxVoiceStep).(*voiceStep)
	return v
}

// grantFree reports whether the step may use model without a grant: only the
// one the administrator chose, and only to listen or speak.
func (v *voiceStep) grantFree(r *http.Request, model string) bool {
	return v != nil && !v.granted && model == v.model && (r.URL.Path == "/v1/audio/transcriptions" || r.URL.Path == "/v1/audio/speech")
}

// checks are the ones of eff that apply to the request.
func (v *voiceStep) checks(eff *secgw.Effective) *secgw.Effective {
	if v == nil {
		return eff
	}
	return eff.SentText()
}

// relaysSpeech reports whether an answer is speech that can be passed on as it
// comes. An adapter that translates needs all of it first.
func (v *voiceStep) relaysSpeech(r *http.Request, resp *http.Response, adapterType string) bool {
	kind := strings.ToLower(resp.Header.Get("Content-Type"))
	return v != nil && r.URL.Path == "/v1/audio/speech" && resp.StatusCode < 300 && plainSpeech(adapterType) &&
		(strings.HasPrefix(kind, "audio/") || strings.HasPrefix(kind, "application/octet-stream"))
}

// relaySpeech passes speech on while it comes, and meters it by the text that
// was sent: a sentence the person talked over was made all the same.
func (s *Server) relaySpeech(ctx context.Context, w http.ResponseWriter, resp *http.Response, event *store.UsageEvent, rates usage.Rates) adapter.Usage {
	copyResponseHeaders(w, resp.Header)
	w.WriteHeader(resp.StatusCode)
	out := adapter.Usage{FinishReason: "stop"}
	var whole []byte
	buf := make([]byte, 16<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			event.ResponseBytes += int64(n)
			if len(whole) < 4<<20 {
				whole = append(whole, buf[:n]...)
			}
			if _, werr := w.Write(buf[:n]); werr != nil && err == nil {
				err = werr
			}
		}
		if err == nil {
			if event.ResponseBytes <= s.Config.MaxResponseBytes {
				continue
			}
			err = errors.New("too large")
		}
		switch {
		case errors.Is(err, io.EOF):
		case callerStopped(ctx):
			out.FinishReason = "interrupted"
		default:
			out.FinishReason, event.ErrorCode = "", CodeUpstreamInterrupted
			s.Logger.WarnContext(ctx, "voice: speech was cut off", "error", err.Error(), "request_id", event.RequestID)
			if step := voiceStepFrom(ctx); step.cut != nil {
				defer step.cut()
			}
		}
		break
	}
	event.SoundSeconds, _ = replySound(event.EndpointPath, whole)
	out.ApplyHeaderQuote(resp.Header)
	s.applyUsage(event, out, rates, -1)
	w.Header().Set("X-Janus-Cost-USD", strconv.FormatFloat(usage.USD(event.CostNano), 'f', -1, 64))
	return out
}
