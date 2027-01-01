package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Custom engines, chat (POST /v1/chat/completions). The proxy runs the
// request exactly like any chat upstream (ingress checks, redaction,
// family instructions, quotas and classification have already run on the
// body); only the upstream call and the translation differ. The send
// returns a customEngineChat adapter the proxy swaps in for this request,
// so the relays (relayBuffered, relayStream), response safety, the stream
// hold-back, usage and the interrupted logic run unchanged on standard
// OpenAI chat answers and chunks:
//
//   - buffered: one engine call; TransformResponse makes chat.completion;
//   - stream (caller stream=true, stream.format sse|ndjson): the engine's
//     stream relayed live, each event turned into chat.completion.chunk
//     frames;
//   - synthetic (caller stream=true, the engine does not stream): one
//     engine call relayed as a stream of role, content, finish, [usage]
//     and [DONE] frames;
//   - fold (caller stream=false, stream.always): the engine's stream read
//     whole and answered as one chat.completion.
//
// Token usage is the engine's (usage paths) when it reports both counts;
// otherwise nothing is reported and applyUsage estimates from bytes
// (AccountingBytes), which is what the request log shows as estimated.

// customChatMode is how a chat request is answered.
type customChatMode int

const (
	customChatBuffered customChatMode = iota
	customChatSynthetic
	customChatStream
	customChatFold
)

// errToolsUnsupported refuses tool calling for a model that has none.
func errToolsUnsupported() *APIError {
	return newError(http.StatusBadRequest, "tools_unsupported", "invalid_request_error", "This model does not support tool calling.").WithParam("tools")
}

// customChatRequest is a chat request read into placeholder values.
type customChatRequest struct {
	values       map[string]any
	sent         []string
	includeUsage bool
}

// readCustomEngineChat reads an OpenAI chat request for a template.
func readCustomEngineChat(body []byte, tpl *customengine.Template, sec *customengine.Section, modelName string) (*customChatRequest, *APIError) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, ErrInvalidRequest("The request body is not a JSON object.")
	}
	present := func(k string) bool {
		switch v := m[k].(type) {
		case nil:
			return false
		case []any:
			return len(v) > 0
		case string:
			return v != "" && v != "none"
		}
		return true
	}
	if present("tools") || present("functions") || present("tool_choice") || present("function_call") {
		return nil, errToolsUnsupported()
	}
	raw, _ := m["messages"].([]any)
	if len(raw) == 0 {
		return nil, ErrInvalidRequest("messages is required: the conversation.").WithParam("messages")
	}
	takesImages := slices.Contains(tpl.Modalities.In, "image")
	q := &customChatRequest{values: map[string]any{customengine.PhModel: modelName}}
	var (
		msgs       []customengine.ChatMessage
		wire       []any
		system     []string
		userImages []string
	)
	for i, x := range raw {
		mm, ok := x.(map[string]any)
		if !ok {
			return nil, ErrInvalidRequest(fmt.Sprintf("messages[%d] must be an object.", i)).WithParam("messages")
		}
		role, _ := mm["role"].(string)
		if _, calls := mm["tool_calls"]; calls || role == "tool" || role == "function" {
			return nil, errToolsUnsupported()
		}
		text, imgs, apiErr := customChatContent(mm["content"], takesImages, i)
		if apiErr != nil {
			return nil, apiErr
		}
		switch role {
		case "system", "developer":
			system = append(system, text)
		case "user", "":
			userImages = imgs
		}
		msgs = append(msgs, customengine.ChatMessage{Role: role, Content: text})
		w := map[string]any{"role": role, "content": text}
		if role == "" {
			w["role"] = "user"
		}
		if len(imgs) > 0 {
			// A model that takes images gets the parts as they came.
			w["content"] = mm["content"]
		}
		wire = append(wire, w)
	}
	v := q.values
	v[customengine.PhMessages] = wire
	v[customengine.PhPromptText] = customengine.RenderTranscript(msgs, sec.ChatFormat)
	if len(system) > 0 {
		v[customengine.PhSystem] = strings.Join(system, "\n\n")
	}
	if len(userImages) > 0 {
		v[customengine.PhImages] = userImages
		q.sent = append(q.sent, customengine.PhImages)
	}
	num := func(keys ...string) (*float64, string, *APIError) {
		for _, k := range keys {
			x, ok := m[k]
			if !ok || x == nil {
				continue
			}
			f, isNum := numberOf(x)
			if _, isStr := x.(string); isStr || !isNum || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, k, ErrInvalidRequest(k + " must be a number.").WithParam(k)
			}
			return &f, k, nil
		}
		return nil, "", nil
	}
	for _, p := range []struct {
		param string
		keys  []string
		whole bool
	}{
		{customengine.PhMaxTokens, []string{"max_tokens", "max_completion_tokens"}, true},
		{customengine.PhTemperature, []string{"temperature"}, false},
		{customengine.PhTopP, []string{"top_p"}, false},
		{customengine.PhSeed, []string{"seed"}, true},
	} {
		f, k, apiErr := num(p.keys...)
		if apiErr != nil {
			return nil, apiErr
		}
		if f == nil {
			continue
		}
		if p.whole {
			if *f != math.Trunc(*f) || (p.param == customengine.PhMaxTokens && *f < 1) {
				return nil, ErrInvalidRequest(k + " must be a whole number.").WithParam(k)
			}
			v[p.param] = int64(*f)
		} else {
			v[p.param] = *f
		}
		q.sent = append(q.sent, p.param)
	}
	switch stop := m["stop"].(type) {
	case nil:
	case string:
		if stop != "" {
			v[customengine.PhStop] = stop
			q.sent = append(q.sent, customengine.PhStop)
		}
	case []any:
		var list []string
		for _, s := range stop {
			str, ok := s.(string)
			if !ok {
				return nil, ErrInvalidRequest("stop must be a string or a list of strings.").WithParam("stop")
			}
			list = append(list, str)
		}
		if len(list) > 0 {
			v[customengine.PhStop] = list
			q.sent = append(q.sent, customengine.PhStop)
		}
	default:
		return nil, ErrInvalidRequest("stop must be a string or a list of strings.").WithParam("stop")
	}
	if rf, ok := m["response_format"].(map[string]any); ok && rf["type"] != "text" {
		// No template place for it: reported in Janus-Ignored-Params.
		q.sent = append(q.sent, "response_format")
	}
	if so, ok := m["stream_options"].(map[string]any); ok {
		q.includeUsage, _ = so["include_usage"].(bool)
	}
	return q, nil
}

// customChatContent reads one message's content: text parts joined, the
// images (data URLs) when the model takes them.
func customChatContent(content any, takesImages bool, i int) (string, []string, *APIError) {
	switch c := content.(type) {
	case nil:
		return "", nil, nil
	case string:
		return c, nil, nil
	case []any:
		var texts, images []string
		for _, p := range c {
			part, _ := p.(map[string]any)
			typ, _ := part["type"].(string)
			switch typ {
			case "text", "input_text":
				if t, ok := part["text"].(string); ok {
					texts = append(texts, t)
				}
			case "image_url", "input_image":
				if !takesImages {
					return "", nil, ErrInvalidRequest("This model does not take images.").WithParam("messages")
				}
				url, _ := part["image_url"].(string)
				if obj, ok := part["image_url"].(map[string]any); ok {
					url, _ = obj["url"].(string)
				}
				if !strings.HasPrefix(url, "data:") {
					return "", nil, ErrInvalidRequest("Send images to this model as data URLs; Janus does not fetch links for it.").WithParam("messages")
				}
				if _, err := customengine.ParseDataURL(url); err != nil {
					return "", nil, ErrInvalidRequest(fmt.Sprintf("messages[%d] has an image that is not a valid data URL.", i)).WithParam("messages")
				}
				images = append(images, url)
			default:
				return "", nil, ErrInvalidRequest(fmt.Sprintf("This model takes text%s only; messages[%d] has a %s part.",
					map[bool]string{true: " and images", false: ""}[takesImages], i, typ)).WithParam("messages")
			}
		}
		return strings.Join(texts, "\n"), images, nil
	}
	return "", nil, ErrInvalidRequest(fmt.Sprintf("messages[%d].content must be a string or a list of parts.", i)).WithParam("messages")
}

// customEngineChatSend answers a chat request on a custom engine. The
// returned adapter replaces the upstream's for this request.
func (s *Server) customEngineChatSend(ctx context.Context, upstream *store.Upstream, apiKey string, model *store.Model, requestedModel string,
	tpl *customengine.Template, sec *customengine.Section, event *store.UsageEvent, body []byte,
) (*http.Response, adapter.Adapter, *APIError) {
	q, apiErr := readCustomEngineChat(body, tpl, sec, model.Name)
	if apiErr != nil {
		return nil, nil, apiErr
	}
	ignored, err := sec.CheckUnmapped(q.sent)
	if err != nil {
		if e := customEngineInputErr(err); e != nil {
			return nil, nil, e
		}
		return nil, nil, ErrInvalidRequest(err.Error())
	}
	base, err := adapter.Get(upstream.AdapterType)
	if err != nil {
		return nil, nil, ErrUpstreamUnavailable(upstream.Name).WithReason(err.Error())
	}
	c := &customEngineChat{Adapter: base, sec: sec, model: requestedModel, id: "chatcmpl-" + event.RequestID,
		created: time.Now().Unix(), usageChunk: q.includeUsage, promptBytes: estimatedPromptBytes(event)}
	streams := sec.Stream.Streams()
	switch {
	case event.Streaming && streams:
		c.mode = customChatStream
	case event.Streaming:
		c.mode = customChatSynthetic
	case streams && sec.Stream.Always:
		c.mode = customChatFold
	}
	render := sec
	if c.mode == customChatStream || c.mode == customChatFold {
		render = sec.StreamSection()
	}
	rendered, err := customengine.Render(render, q.values)
	if err != nil {
		if e := customEngineInputErr(err); e != nil {
			return nil, nil, e
		}
		return nil, nil, ErrUpstreamUnavailable(upstream.Name).WithReason("The template of " + model.PublicName() + " cannot be filled: " + err.Error())
	}
	var resp *http.Response
	if c.mode == customChatBuffered || c.mode == customChatSynthetic {
		payload, _, apiErr := s.customEngineCallWith(ctx, s.customEngineClientLong(ctx, upstream), upstream, apiKey, model, sec, rendered)
		if apiErr != nil {
			return nil, nil, apiErr
		}
		ct := "application/json"
		if c.mode == customChatSynthetic {
			ct = "text/event-stream"
		}
		resp = synthesized(http.StatusOK, ct, payload, nil)
	} else if resp, apiErr = s.customEngineOpen(ctx, upstream, apiKey, model, sec, rendered); apiErr != nil {
		return nil, nil, apiErr
	}
	if len(ignored) > 0 {
		resp.Header.Set(headerIgnoredParams, strings.Join(ignored, ","))
	}
	return resp, c, nil
}

// customEngineOpen sends a streamed call and returns the live answer with
// a clean header set (the engine's headers are never relayed). The
// template's time limit bounds the whole stream, the gateway's total
// timeout each silence between events, and the template's response cap
// the bytes read (past it the body fails rather than ending early).
func (s *Server) customEngineOpen(ctx context.Context, upstream *store.Upstream, apiKey string, model *store.Model, sec *customengine.Section, rendered *customengine.Rendered) (*http.Response, *APIError) {
	timeout := customEngineTimeout(sec)
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	client := s.customEngineClient(ctx, upstream)
	req, err := s.customEngineRequest(callCtx, upstream, apiKey, model.Name, rendered, client)
	if err != nil {
		cancel()
		return nil, ErrUpstreamUnavailable(upstream.Name).WithReason(err.Error())
	}
	timedOut := func() bool { return errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil }
	resp, err := doUpstream(client, req, true, s.effectiveUpstreamTimeouts(ctx).Total)
	if err != nil {
		cancel()
		switch {
		case timedOut():
			return nil, errCustomEngineTimeout(upstream.Name, timeout)
		case ctx.Err() != nil:
			return nil, ErrUpstreamUnavailable(upstream.Name)
		}
		s.Metrics.UpstreamErrors.WithLabelValues(upstream.Name, "unreachable").Inc()
		if errors.Is(err, errRedirectElsewhere) {
			return nil, errCustomEngine(upstream.Name, errRedirectElsewhere.Error())
		}
		return nil, errCustomEngine(upstream.Name, "the engine could not be reached")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		cancel()
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return nil, errCustomEngineRefused(customengine.ErrorMessage(payload, sec.Response.Error))
		}
		s.Metrics.UpstreamErrors.WithLabelValues(upstream.Name, strconv.Itoa(resp.StatusCode)).Inc()
		return nil, errCustomEngine(upstream.Name, "HTTP "+strconv.Itoa(resp.StatusCode)+": "+customengine.ErrorMessage(payload, sec.Response.Error))
	}
	h := http.Header{}
	h.Set("Content-Type", "text/event-stream")
	body := &customEngineStreamBody{rc: resp.Body, limit: sec.Limits.ResponseCap(), cancel: cancel, timedOut: timedOut, timeout: timeout}
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: h, Body: body, ContentLength: -1, ProtoMajor: 1, ProtoMinor: 1}, nil
}

// customEngineStreamBody is a streamed engine answer: capped, and the
// call's time limit released when it is closed.
type customEngineStreamBody struct {
	rc       io.ReadCloser
	limit    int64
	read     int64
	cancel   context.CancelFunc
	timedOut func() bool
	timeout  time.Duration
}

func (b *customEngineStreamBody) Read(p []byte) (int, error) {
	if b.read > b.limit {
		return 0, fmt.Errorf("the engine's answer is larger than the template's limit of %d bytes", b.limit)
	}
	n, err := b.rc.Read(p)
	b.read += int64(n)
	if b.read > b.limit {
		n -= int(b.read - b.limit)
		return max(n, 0), fmt.Errorf("the engine's answer is larger than the template's limit of %d bytes", b.limit)
	}
	if err != nil && err != io.EOF && b.timedOut() {
		err = fmt.Errorf("the engine did not finish within %d seconds", int(b.timeout.Seconds()))
	}
	return n, err
}

func (b *customEngineStreamBody) Close() error {
	err := b.rc.Close()
	b.cancel()
	return err
}

// customEngineChat is the per-request adapter of a custom engine chat: it
// reads the engine's native answer (usage, finish) and writes the OpenAI
// one.
type customEngineChat struct {
	adapter.Adapter
	sec        *customengine.Section
	model      string
	id         string
	created    int64
	mode       customChatMode
	usageChunk bool
	// promptBytes sizes the prompt for the estimate, as applyUsage does.
	promptBytes int64
}

// customChatResult is a whole reply read from the engine.
type customChatResult struct {
	text, finish             string
	promptTokens, completion *int64
}

// read parses a buffered answer, or folds a streamed one.
func (c *customEngineChat) read(native []byte) (customChatResult, error) {
	if c.mode != customChatFold {
		r, err := customengine.ParseChatReplyBody(native, c.sec)
		if err != nil {
			return customChatResult{}, err
		}
		return customChatResult{text: r.Text, finish: r.Finish, promptTokens: r.PromptTokens, completion: r.CompletionTokens}, nil
	}
	var out customChatResult
	var b strings.Builder
	ended := false
	for _, line := range bytes.Split(native, []byte("\n")) {
		ev, ok, err := customengine.ParseChatEvent(line, c.sec.Stream, c.sec.Usage)
		if err != nil {
			return out, err
		}
		if !ok {
			continue
		}
		if ev.Error != "" {
			return out, errors.New(ev.Error)
		}
		b.WriteString(ev.Delta)
		if ev.Finish != "" {
			out.finish = ev.Finish
		}
		if ev.PromptTokens != nil {
			out.promptTokens = ev.PromptTokens
		}
		if ev.CompletionTokens != nil {
			out.completion = ev.CompletionTokens
		}
		if ev.Done {
			ended = true
			break
		}
	}
	if !ended && out.finish == "" && c.streamEnds() {
		return out, errReplyCut
	}
	out.text = b.String()
	return out, nil
}

func (r customChatResult) usage(finish string) adapter.Usage {
	u := adapter.Usage{FinishReason: finish}
	if r.promptTokens != nil && r.completion != nil {
		u.TokensIn, u.TokensOut, u.Reported = *r.promptTokens, *r.completion, true
	}
	return u
}

// usageBlock is the OpenAI usage the caller sees: the engine's counts,
// else the same byte estimate applyUsage records.
func (c *customEngineChat) usageBlock(in, out *int64, textBytes int64) map[string]any {
	var pt, ct int64
	if in != nil && out != nil {
		pt, ct = *in, *out
	} else {
		pt, ct = usage.EstimateTokensFromBytes(c.promptBytes), usage.EstimateTokensFromBytes(textBytes)
	}
	return map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}
}

// ExtractUsage reads the engine's usage and finish from a buffered or
// folded answer.
func (c *customEngineChat) ExtractUsage(native []byte) (adapter.Usage, bool) {
	r, err := c.read(native)
	if err != nil {
		return adapter.Usage{}, false
	}
	u := r.usage(customengine.MapFinish(r.finish, c.sec.Response.FinishMap))
	return u, u.Reported
}

// TransformResponse writes the OpenAI chat.completion.
func (c *customEngineChat) TransformResponse(_ *adapter.Request, native []byte) ([]byte, error) {
	r, err := c.read(native)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"id": c.id, "object": "chat.completion", "created": c.created, "model": c.model,
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": r.text},
			"finish_reason": customengine.MapFinish(r.finish, c.sec.Response.FinishMap)}},
		"usage": c.usageBlock(r.promptTokens, r.completion, int64(len(r.text)))})
}

// BuffersEventStream: a caller that asked for one body gets a stream-only
// engine's stream folded.
func (c *customEngineChat) BuffersEventStream(*adapter.Request) bool { return c.mode == customChatFold }

// NewStreamTransformer turns the engine's events (or, synthetic, its one
// answer) into chat.completion.chunk frames.
func (c *customEngineChat) NewStreamTransformer(_ *adapter.Request, h http.Header) adapter.StreamTransformer {
	h.Set("Content-Type", "text/event-stream")
	h.Del("Content-Length")
	return &customChatStreamer{c: c}
}

// NewStreamCollector reads the engine's usage and finish from the native
// lines as they are relayed.
func (c *customEngineChat) NewStreamCollector() adapter.StreamCollector {
	return &customChatCollector{c: c}
}

// streamEnds reports a stream whose end Janus can recognize (a done
// marker or path, or a finish path).
func (c *customEngineChat) streamEnds() bool {
	st := c.sec.Stream
	return st != nil && (st.Done != "" || st.DonePath != "" || st.Finish != "")
}

type customChatStreamer struct {
	c         *customEngineChat
	roleSent  bool
	done      bool
	sawFinish bool
	finish    string
	textBytes int64
	in, out   *int64
	buf       bytes.Buffer
}

func (t *customChatStreamer) frame(v any) []byte {
	b, _ := json.Marshal(v)
	return append(append([]byte("data: "), b...), '\n', '\n')
}

func (t *customChatStreamer) chunk(delta map[string]any, finish any) []byte {
	return t.frame(map[string]any{"id": t.c.id, "object": "chat.completion.chunk", "created": t.c.created, "model": t.c.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
}

func (t *customChatStreamer) content(text string) []byte {
	var out []byte
	if !t.roleSent {
		t.roleSent = true
		out = t.chunk(map[string]any{"role": "assistant", "content": ""}, nil)
	}
	if text != "" {
		t.textBytes += int64(len(text))
		out = append(out, t.chunk(map[string]any{"content": text}, nil)...)
	}
	return out
}

// tail is the finish chunk, the usage chunk when asked for, and [DONE];
// written once.
func (t *customChatStreamer) tail() []byte {
	if t.done {
		return nil
	}
	t.done = true
	out := t.content("")
	finish := t.finish
	if finish == "" {
		finish = customengine.FinishStop
	}
	out = append(out, t.chunk(map[string]any{}, finish)...)
	if t.c.usageChunk {
		out = append(out, t.frame(map[string]any{"id": t.c.id, "object": "chat.completion.chunk", "created": t.c.created, "model": t.c.model,
			"choices": []any{}, "usage": t.c.usageBlock(t.in, t.out, t.textBytes)})...)
	}
	return append(out, "data: [DONE]\n\n"...)
}

func (t *customChatStreamer) errorFrame(msg string) []byte {
	t.done = true
	return t.frame(map[string]any{"error": map[string]any{"message": "The engine reported an error: " + msg, "type": "upstream_error", "code": CodeUpstreamDown}})
}

func (t *customChatStreamer) TransformStreamLine(line []byte) ([]byte, error) {
	if t.c.mode == customChatSynthetic {
		t.buf.Write(line)
		return nil, nil
	}
	if t.done {
		return nil, nil
	}
	ev, ok, err := customengine.ParseChatEvent(line, t.c.sec.Stream, t.c.sec.Usage)
	if err != nil || !ok {
		return nil, err
	}
	if ev.Error != "" {
		return t.errorFrame(ev.Error), nil
	}
	var out []byte
	if ev.Delta != "" {
		out = t.content(ev.Delta)
	}
	if ev.Finish != "" {
		t.sawFinish = true
		t.finish = customengine.MapFinish(ev.Finish, t.c.sec.Response.FinishMap)
	}
	if ev.PromptTokens != nil {
		t.in = ev.PromptTokens
	}
	if ev.CompletionTokens != nil {
		t.out = ev.CompletionTokens
	}
	if ev.Done {
		out = append(out, t.tail()...)
	}
	return out, nil
}

// FinishStream closes a stream that ended without a done marker: the
// synthetic stream's whole reply, or the tail when the engine's end can
// be trusted (it gave a finish reason, or the template names no end).
func (t *customChatStreamer) FinishStream() []byte {
	if t.done {
		return nil
	}
	if t.c.mode == customChatSynthetic {
		r, err := customengine.ParseChatReplyBody(t.buf.Bytes(), t.c.sec)
		if err != nil {
			return t.errorFrame(err.Error())
		}
		t.finish = customengine.MapFinish(r.Finish, t.c.sec.Response.FinishMap)
		t.in, t.out = r.PromptTokens, r.CompletionTokens
		out := t.content(r.Text)
		return append(out, t.tail()...)
	}
	if t.sawFinish || !t.c.streamEnds() {
		return t.tail()
	}
	return nil
}

type customChatCollector struct {
	c       *customEngineChat
	u       adapter.Usage
	in, out *int64
	buf     bytes.Buffer
}

func (k *customChatCollector) Feed(line []byte) {
	if k.c.mode == customChatSynthetic {
		k.buf.Write(line)
		return
	}
	ev, ok, err := customengine.ParseChatEvent(line, k.c.sec.Stream, k.c.sec.Usage)
	if err != nil || !ok || ev.Error != "" {
		return
	}
	if ev.Finish != "" {
		k.u.FinishReason = customengine.MapFinish(ev.Finish, k.c.sec.Response.FinishMap)
	}
	if ev.Done && k.u.FinishReason == "" {
		k.u.FinishReason = customengine.FinishStop
	}
	if ev.PromptTokens != nil {
		k.in = ev.PromptTokens
	}
	if ev.CompletionTokens != nil {
		k.out = ev.CompletionTokens
		k.u.UsageFrames++
	}
}

func (k *customChatCollector) Usage() adapter.Usage {
	if k.c.mode == customChatSynthetic {
		r, err := customengine.ParseChatReplyBody(k.buf.Bytes(), k.c.sec)
		if err != nil {
			return adapter.Usage{}
		}
		return customChatResult{promptTokens: r.PromptTokens, completion: r.CompletionTokens}.usage(customengine.MapFinish(r.Finish, k.c.sec.Response.FinishMap))
	}
	u := k.u
	if k.in != nil && k.out != nil {
		u.TokensIn, u.TokensOut, u.Reported = *k.in, *k.out, true
	}
	return u
}
