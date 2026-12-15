package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/websearch"
)

// Stopping a reply from the OTHER replica. Dev and prod run two replicas
// behind one load balancer, so the stop request often reaches the pod that
// does not own the run. These tests run two Server instances on one store
// (the second shares the session store, as replicas share sessions), start
// a reply on A, stop it on B, and measure how long the run takes to stop in
// each phase: waiting for the first token, streaming, and inside a slow
// Janus-run tool (page reading, picture making, a video job).

// chatStopBudget is how long a stop may take to land anywhere: the
// product's own work (the stop flag, the cancel, closing the upstream call,
// writing the reply as stopped). It does not cover time the database itself
// is unavailable; see stopClock.
const chatStopBudget = 1500 * time.Millisecond

// stopClock times a stop and measures how long the store was unavailable
// while it landed.
//
// The SQLite test store runs on ONE writer connection and every commit
// fsyncs. On a loaded CI runner a single commit (often an unrelated usage
// row) can hold that connection for seconds, and every step of a stop is a
// store call queued behind it (the stop flag, the owner's poll, the reply's
// row), so the wall clock then measures the runner's disk, not Janus: a CI
// run saw the reply marked stopped 6.1 s after the stop while the upstream
// call had closed at 1.3 s, and holding the writer for 4.8 s inside a usage
// insert reproduces that message exactly. A probe reads through the same
// connection every few milliseconds; a read that waits is time the store
// was unavailable, and a check allows chatStopBudget plus that measured
// wait. A product wait that is not the database (a fixed timeout, a wait
// for usage before writing the stop) leaves the probe fast and still fails
// against chatStopBudget.
type stopClock struct {
	t0    time.Time
	mu    sync.Mutex
	waits [][2]time.Time
	// reading is when the probe's current read started (zero between
	// reads). A read still waiting when a check runs counts too: the
	// store call being timed can take the connection ahead of it.
	reading time.Time
}

// stopProbeSlow is how long a one-row read may take before the probe counts
// it as the store being unavailable (a read normally takes well under 1 ms).
const stopProbeSlow = 50 * time.Millisecond

// probeStore reads msgID in a loop until the test ends, recording every
// read that had to wait.
func (c *stopClock) probeStore(t *testing.T, h *harness, msgID string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			start := time.Now()
			c.mu.Lock()
			c.reading = start
			c.mu.Unlock()
			_, _ = h.store.ChatMessage(ctx, msgID)
			end := time.Now()
			c.mu.Lock()
			c.reading = time.Time{}
			if end.Sub(start) > stopProbeSlow {
				c.waits = append(c.waits, [2]time.Time{start, end})
			}
			c.mu.Unlock()
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

// storeWait is how long the store was unavailable between the stop and at.
func (c *stopClock) storeWait(at time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var d time.Duration
	waits := c.waits
	if !c.reading.IsZero() && at.Sub(c.reading) > stopProbeSlow {
		waits = append(waits[:len(waits):len(waits)], [2]time.Time{c.reading, at})
	}
	for _, w := range waits {
		from, to := w[0], w[1]
		if from.Before(c.t0) {
			from = c.t0
		}
		if to.After(at) {
			to = at
		}
		if to.After(from) {
			d += to.Sub(from)
		}
	}
	return d
}

// within fails the test when what landed at took longer after the stop
// than budget plus the time the store was unavailable meanwhile.
func (c *stopClock) within(t *testing.T, what string, at time.Time, budget time.Duration) {
	t.Helper()
	lag, wait := at.Sub(c.t0), c.storeWait(at)
	t.Logf("%s %v after the stop (store unavailable %v of it)", what, lag.Round(time.Millisecond), wait.Round(time.Millisecond))
	if lag-wait > budget {
		t.Errorf("%s %v after the stop, of which the store was unavailable %v: want < %v plus that", what, lag, wait, budget)
	}
}

// chatReplicaB is another Janus process on the same database.
func chatReplicaB(t *testing.T, h *harness) http.Handler {
	t.Helper()
	a := h.server
	b := &Server{Config: a.Config, Store: a.Store, Sessions: a.Sessions, Cipher: a.Cipher, Quota: a.Quota,
		Metrics: a.Metrics, Alerts: a.Alerts, Discovery: a.Discovery, Logger: a.Logger, StartedAt: time.Now()}
	return b.Handler()
}

func doOn(handler http.Handler, sess *auth.Session, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: sess.ID})
	req.Header.Set(auth.CSRFHeader, sess.CSRFToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// stopUpstream is a slow model engine. phase picks what is slow.
type stopUpstream struct {
	mu      sync.Mutex
	phase   string
	started chan string
	closed  chan time.Time
	deleted chan string
	chats   []string
}

func newStopUpstream(t *testing.T, h *harness, phase string) *stopUpstream {
	t.Helper()
	u := &stopUpstream{phase: phase, started: make(chan string, 8), closed: make(chan time.Time, 8), deleted: make(chan string, 8)}
	var videoOnce sync.Once
	repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		switch {
		case r.URL.Path == "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
			return
		case r.URL.Path == "/v1/images/generations":
			// Read the body: the server notices a closed connection
			// only once the request body is consumed.
			_, _ = io.ReadAll(r.Body)
			u.started <- "image"
			<-ctx.Done()
			u.closed <- time.Now()
			return
		case r.Method == http.MethodPost && r.URL.Path == "/v1/videos":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"vid_stop","status":"queued"}`))
			return
		case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/vid_stop" && u.phase == "video_poll":
			// The status check hangs: the stop lands while it is in flight.
			videoOnce.Do(func() { u.started <- "video" })
			<-ctx.Done()
			u.closed <- time.Now()
			return
		case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/vid_stop":
			videoOnce.Do(func() { u.started <- "video" })
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"vid_stop","status":"in_progress"}`))
			return
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/videos/"):
			u.deleted <- strings.TrimPrefix(r.URL.Path, "/v1/videos/")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"vid_stop","deleted":true}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		b := string(body)
		u.mu.Lock()
		u.chats = append(u.chats, b)
		u.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		rounds := strings.Count(b, `"role":"tool"`)
		tool := map[string]string{"image": "create_image", "video": "create_video", "video_poll": "create_video", "page": "read_page"}[u.phase]
		switch {
		case u.phase == "first_token":
			u.started <- "first_token"
			<-ctx.Done()
			u.closed <- time.Now()
			return
		case u.phase == "stream":
			w.WriteHeader(http.StatusOK)
			for i := 0; ; i++ {
				if _, err := fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"word%d \"}}]}\n\n", i); err != nil {
					break
				}
				flusher.Flush()
				if i == 3 {
					u.started <- "stream"
				}
				select {
				case <-ctx.Done():
					u.closed <- time.Now()
					return
				case <-time.After(30 * time.Millisecond):
				}
			}
			return
		case tool != "" && rounds == 0 && offered(b, tool):
			args := map[string]string{"create_image": `{"prompt":"a lighthouse"}`, "create_video": `{"prompt":"waves"}`,
				"read_page": `{"url":"https://example.com/slow"}`}[tool]
			a, _ := json.Marshal(args)
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Working on it.\"}}]}\n\n")
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":%s}}]}}]}\n\n", tool, a)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":9}}\n\ndata: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"All done.\"}}]}\n\n" +
			"data: {\"choices\":[{\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"))
	})
	return u
}

// stopFromOtherReplica sends a message on A, waits for the slow phase,
// stops the run on B and returns the stop's clock, the moment the reply
// was seen marked stopped, and the reply's message id.
func stopFromOtherReplica(t *testing.T, h *harness, sess *auth.Session, u *stopUpstream, content string) (*stopClock, time.Time, string) {
	t.Helper()
	b := chatReplicaB(t, h)
	conv := chatConversationFor(t, h, sess, "test-model")
	sent := chatSend(t, h, sess, conv, map[string]any{"content": content})
	runID := sent["run_id"].(string)
	msgID := sent["assistant_message"].(map[string]any)["id"].(string)
	select {
	case <-u.started:
	// Reaching the slow phase (a model turn, a tool call, then the media
	// job) is harness setup, not what is measured: the stop budget starts
	// after it. A loaded FIPS runner needed more than 10 s here.
	case <-time.After(60 * time.Second):
		t.Fatal("the slow phase never started")
	}
	time.Sleep(150 * time.Millisecond)
	clk := &stopClock{}
	clk.probeStore(t, h, msgID)
	t0 := time.Now()
	clk.t0 = t0
	if rec := doOn(b, sess, http.MethodPost, "/api/v1/chat/runs/"+runID+"/stop"); rec.Code != http.StatusAccepted {
		t.Fatalf("stop on replica B: %d %s", rec.Code, rec.Body.String())
	}
	// A harness budget, not the product's: generous so a stalled store
	// shows up as a measured lag (checked by the callers) rather than a
	// timeout here.
	for time.Since(t0) < 30*time.Second {
		m, err := h.store.ChatMessage(context.Background(), msgID)
		if err == nil && m.Status != store.ChatStatusStreaming {
			if m.Status != store.ChatStatusStopped {
				t.Fatalf("reply status = %s, want stopped", m.Status)
			}
			return clk, time.Now(), msgID
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the reply never stopped")
	return clk, time.Time{}, ""
}

func upstreamClosedWithin(t *testing.T, u *stopUpstream, clk *stopClock, what string) {
	t.Helper()
	select {
	case at := <-u.closed:
		clk.within(t, what+": upstream request closed", at, chatStopBudget)
	case <-time.After(30 * time.Second):
		t.Fatalf("%s: the upstream request was never closed", what)
	}
}

func TestChatStopFromOtherReplicaWhileWaitingForTheFirstToken(t *testing.T) {
	h, sess := chatHarness(t)
	u := newStopUpstream(t, h, "first_token")
	clk, at, _ := stopFromOtherReplica(t, h, sess, u, "Think hard")
	clk.within(t, "first token: reply marked stopped", at, chatStopBudget)
	upstreamClosedWithin(t, u, clk, "first token")
}

func TestChatStopFromOtherReplicaWhileStreaming(t *testing.T) {
	h, sess := chatHarness(t)
	u := newStopUpstream(t, h, "stream")
	clk, at, msgID := stopFromOtherReplica(t, h, sess, u, "Write a long story")
	clk.within(t, "streaming: reply marked stopped", at, chatStopBudget)
	upstreamClosedWithin(t, u, clk, "streaming")
	// What was generated before the stop is kept and billed once.
	m, _ := h.store.ChatMessage(context.Background(), msgID)
	if text := h.server.chatDecrypt(m.ContentEnc); !strings.Contains(text, "word0") {
		t.Fatalf("partial text not kept: %q", text)
	}
	var mine []*store.UsageEvent
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mine = mine[:0]
		for _, ev := range h.waitForUsageEvents(1) {
			if ev.RequestID == m.RequestID {
				mine = append(mine, ev)
			}
		}
		if len(mine) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(mine) != 1 || mine[0].TokensOut <= 0 {
		t.Fatalf("the stopped reply's usage = %d events %+v, want one with its output tokens", len(mine), mine)
	}
	// A stream stopped mid-way already answered 200: it keeps that status
	// and its partial tokens (billed once); only calls cut before they
	// answered are recorded as stopped (499).
	if mine[0].HTTPStatus != http.StatusOK || mine[0].ErrorCode != "" {
		t.Fatalf("mid-stream stop recorded %d %q, want 200 with no error code", mine[0].HTTPStatus, mine[0].ErrorCode)
	}
}

// chatStoppedEvents waits for the stopped reply's calls to be recorded and
// returns them by client app.
func chatStoppedEvents(t *testing.T, h *harness, want ...string) map[string]*store.UsageEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := map[string]*store.UsageEvent{}
		for _, ev := range h.waitForUsageEvents(1) {
			got[ev.ClientApp+" "+ev.EndpointPath] = ev
		}
		all := true
		for _, w := range want {
			if got[w] == nil {
				all = false
			}
		}
		if all {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("recorded calls %v, want %v", got, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Stopping a reply before the model answered records the cancelled call as
// stopped (499 request.stopped, nothing billed), not as a server error.
func TestChatStopBeforeTheFirstTokenRecordsStopped(t *testing.T) {
	h, sess := chatHarness(t)
	u := newStopUpstream(t, h, "first_token")
	stopFromOtherReplica(t, h, sess, u, "Think hard")
	ev := chatStoppedEvents(t, h, "janus-chat /v1/chat/completions")["janus-chat /v1/chat/completions"]
	if ev.HTTPStatus != StatusClientClosedRequest || ev.ErrorCode != CodeRequestStopped || ev.TokensOut != 0 || ev.CostNano != 0 {
		t.Fatalf("stopped reply recorded %d %q (%d tokens, %d nano), want 499 %q, nothing billed",
			ev.HTTPStatus, ev.ErrorCode, ev.TokensOut, ev.CostNano, CodeRequestStopped)
	}
}

// Stopping a reply while it makes a picture records the cancelled image
// call (and the follow-up round the stop cut short) as stopped; the round
// that already answered keeps its 200 and its tokens.
func TestChatStopWhileMakingAPictureRecordsStopped(t *testing.T) {
	h, sess := chatHarness(t)
	addImageModel(t, h, "test-image")
	u := newStopUpstream(t, h, "image")
	stopFromOtherReplica(t, h, sess, u, "Draw a lighthouse")
	got := chatStoppedEvents(t, h, "janus-chat-media /v1/images/generations", "janus-chat /v1/chat/completions")
	img := got["janus-chat-media /v1/images/generations"]
	if img.HTTPStatus != StatusClientClosedRequest || img.ErrorCode != CodeRequestStopped || img.CostNano != 0 {
		t.Fatalf("stopped picture recorded %d %q (%d nano), want 499 %q at no cost", img.HTTPStatus, img.ErrorCode, img.CostNano, CodeRequestStopped)
	}
	if first := got["janus-chat /v1/chat/completions"]; first.HTTPStatus != http.StatusOK || first.TokensOut <= 0 {
		t.Fatalf("the answered round recorded %d with %d tokens, want 200 with its tokens", first.HTTPStatus, first.TokensOut)
	}
	for k, ev := range got {
		if ev.HTTPStatus >= 500 {
			t.Errorf("%s recorded %d %q: a stop must not look like a server error", k, ev.HTTPStatus, ev.ErrorCode)
		}
	}
}

func TestChatStopFromOtherReplicaWhileReadingAPage(t *testing.T) {
	h, sess := chatHarness(t)
	u := newStopUpstream(t, h, "page")
	prev := chatFetchPage
	chatFetchPage = func(ctx context.Context, raw string) (*websearch.Page, error) {
		u.started <- "page"
		<-ctx.Done()
		u.closed <- time.Now()
		return nil, ctx.Err()
	}
	t.Cleanup(func() { chatFetchPage = prev })
	clk, at, _ := stopFromOtherReplica(t, h, sess, u, "Read https://example.com/slow")
	clk.within(t, "page reading: reply marked stopped", at, chatStopBudget)
	upstreamClosedWithin(t, u, clk, "page reading")
}

func TestChatStopFromOtherReplicaWhileMakingAPicture(t *testing.T) {
	h, sess := chatHarness(t)
	addImageModel(t, h, "test-image")
	u := newStopUpstream(t, h, "image")
	clk, at, _ := stopFromOtherReplica(t, h, sess, u, "Draw a lighthouse")
	clk.within(t, "picture: reply marked stopped", at, chatStopBudget)
	upstreamClosedWithin(t, u, clk, "picture")
}

func TestChatStopFromOtherReplicaWhileAVideoIsMade(t *testing.T) {
	h, sess := chatHarness(t)
	addMediaModel(t, h, "test-video", []string{"video"})
	u := newStopUpstream(t, h, "video")
	clk, at, msgID := stopFromOtherReplica(t, h, sess, u, "Make a video of waves")
	clk.within(t, "video: reply marked stopped", at, chatStopBudget)
	// The job is cancelled at the engine, not left running for nobody.
	select {
	case id := <-u.deleted:
		if id != "vid_stop" {
			t.Fatalf("cancelled %q", id)
		}
		t.Logf("video: job cancelled at the engine %v after the stop", time.Since(clk.t0).Round(time.Millisecond))
	case <-time.After(30 * time.Second):
		t.Fatal("the video job was not cancelled at the engine")
	}
	footerAttachedWithin(t, h, msgID, clk)
}

// A stopped reply stays in later context with a short note: its partial
// text plus "[The user stopped this reply …]"; one stopped before any text
// becomes a minimal turn (it used to be dropped, so the model answered the
// stopped question again); a tool that was running is named.
func TestChatContextKeepsStoppedReplies(t *testing.T) {
	h, _ := chatHarness(t)
	s := h.server
	ctx := context.Background()
	enc := func(text string) string {
		e, err := s.chatEncrypt(text)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	live := &chatLiveRun{}
	live.extras.addActivity(chatActivity{Type: store.ChatToolImage, Status: "searching", Query: "a fox"})
	chatToolEnd(canceledCtx(), live, chatActivity{Type: store.ChatToolImage}, "stopped")
	msgs := []*store.ChatMessage{
		{ID: "u1", Role: store.ChatRoleUser, ContentEnc: enc("Tell me a long story"), Status: store.ChatStatusComplete},
		{ID: "a1", ParentID: "u1", Role: store.ChatRoleAssistant, ContentEnc: enc("Once upon a time"), Status: store.ChatStatusStopped},
		{ID: "u2", ParentID: "a1", Role: store.ChatRoleUser, ContentEnc: enc("What is 2+2?"), Status: store.ChatStatusComplete},
		{ID: "a2", ParentID: "u2", Role: store.ChatRoleAssistant, ContentEnc: enc(""), Status: store.ChatStatusStopped},
		{ID: "u3", ParentID: "a2", Role: store.ChatRoleUser, ContentEnc: enc("Draw a fox"), Status: store.ChatStatusComplete},
		{ID: "a3", ParentID: "u3", Role: store.ChatRoleAssistant, ContentEnc: enc(""), Status: store.ChatStatusStopped, ExtrasEnc: s.chatEncodeExtras(&live.extras)},
		{ID: "u4", ParentID: "a3", Role: store.ChatRoleUser, ContentEnc: enc("Never mind, hi"), Status: store.ChatStatusComplete},
	}
	byID := map[string]*store.ChatMessage{}
	for _, m := range msgs {
		byID[m.ID] = m
	}
	wire := s.chatHistory(ctx, &chatHistoryBuild{s: s, model: "test-model", user: h.user}, byID, map[string][]*store.ChatAttachment{}, "u4")
	if len(wire) != 7 {
		t.Fatalf("history has %d turns, want 7 (every stopped reply kept): %+v", len(wire), wire)
	}
	if got := wire[1].Content; got != "Once upon a time\n\n[The user stopped this reply before it finished. Do not continue or repeat it unless they ask.]" {
		t.Errorf("stopped with text = %q", got)
	}
	if got := wire[3].Content; wire[3].Role != store.ChatRoleAssistant ||
		got != "(The user stopped this reply before it answered. Do not answer that message now unless they ask again; respond to what they say next.)" {
		t.Errorf("stopped before any text = %q", got)
	}
	if got, _ := wire[5].Content.(string); !strings.Contains(got, "stopped this reply before it answered, while it was making a picture.") {
		t.Errorf("stopped during a tool = %q", got)
	}
	// A blocked reply's question is still left out (unchanged rule).
	byID["a1"].Status = store.ChatStatusBlocked
	wire = s.chatHistory(ctx, &chatHistoryBuild{s: s, model: "test-model", user: h.user}, byID, map[string][]*store.ChatAttachment{}, "u4")
	for _, w := range wire {
		if c, _ := w.Content.(string); strings.Contains(c, "long story") || strings.Contains(c, "Once upon") {
			t.Fatalf("a blocked turn came back: %+v", wire)
		}
	}
}

func canceledCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// After a stop (on the other replica, mid-tool), the next message's
// context carries the stopped reply with its note.
func TestChatNextMessageSeesTheStoppedReply(t *testing.T) {
	h, sess := chatHarness(t)
	u := newStopUpstream(t, h, "page")
	prev := chatFetchPage
	chatFetchPage = func(ctx context.Context, raw string) (*websearch.Page, error) {
		u.started <- "page"
		<-ctx.Done()
		return nil, ctx.Err()
	}
	t.Cleanup(func() { chatFetchPage = prev })
	_, _, msgID := stopFromOtherReplica(t, h, sess, u, "Read https://example.com/slow")
	m, err := h.store.ChatMessage(context.Background(), msgID)
	if err != nil {
		t.Fatal(err)
	}
	e := h.server.chatDecodeExtras(m.ExtrasEnc)
	if e == nil || len(e.Activity) != 1 || e.Activity[0].Status != chatActivityStopped {
		t.Fatalf("activity of the stopped reply = %+v", e)
	}
	u.mu.Lock()
	u.phase = ""
	u.mu.Unlock()
	sent := chatSend(t, h, sess, m.ConversationID, map[string]any{"content": "Forget that. Say hi."})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	u.mu.Lock()
	last := u.chats[len(u.chats)-1]
	u.mu.Unlock()
	if !strings.Contains(last, "Working on it.") || !strings.Contains(last, "[The user stopped this reply before it finished, while it was reading a web page.") {
		t.Fatalf("the next request lacks the stopped reply and its note: %s", last)
	}
}

// A stop that lands while a video status check is in flight (the engine's
// answer hangs) ends the reply, closes the engine call and cancels the job
// at once. The check used to follow the job up on a detached context, so
// the reply sat out the engine call (or a busy store write, 5 s) first.
func TestChatStopFromOtherReplicaDuringAVideoStatusCheck(t *testing.T) {
	h, sess := chatHarness(t)
	addMediaModel(t, h, "test-video", []string{"video"})
	u := newStopUpstream(t, h, "video_poll")
	clk, at, msgID := stopFromOtherReplica(t, h, sess, u, "Make a video of waves")
	clk.within(t, "video status check: reply marked stopped", at, chatStopBudget)
	upstreamClosedWithin(t, u, clk, "video status check")
	select {
	case id := <-u.deleted:
		if id != "vid_stop" {
			t.Fatalf("cancelled %q", id)
		}
		clk.within(t, "video status check: job cancelled at the engine", time.Now(), chatStopBudget)
	case <-time.After(30 * time.Second):
		t.Fatal("the video job was not cancelled at the engine")
	}
	footerAttachedWithin(t, h, msgID, clk)
}

// footerAttachedWithin checks that a stopped reply's footer gets the usage
// of what it already made soon after the stop. The calls Janus answers from
// its own record (a Janus-run video job's status checks and cancel) write no
// usage row; counting them made the footer wait chatUsageWaitTimeout (5 s)
// for rows that never come.
func footerAttachedWithin(t *testing.T, h *harness, msgID string, clk *stopClock) {
	t.Helper()
	// Under chatUsageWaitTimeout: a footer that sat out the whole usage
	// wait (for rows that are never written) fails even on a fast store.
	budget := chatUsageWaitTimeout - time.Second
	for time.Since(clk.t0) < chatUsageWaitTimeout+30*time.Second {
		if m, err := h.store.ChatMessage(context.Background(), msgID); err == nil && m.TokensOut > 0 {
			clk.within(t, "footer usage attached", time.Now(), budget)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the stopped reply's usage was never attached")
}
