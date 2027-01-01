package httpapi

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// stallingFinalStore is the store behind a SQLite writer stalled on fsync:
// a reply's first final writes hang past their timeout. "stall" hangs and
// writes nothing; "late" writes, then hangs, so the caller sees a timeout
// for a write that committed.
type stallingFinalStore struct {
	real *store.Store
	mu   sync.Mutex
	plan map[string][]string // "message stopped" / "run stopped" -> the first calls' fates
	hits map[string]int
}

func (f *stallingFinalStore) fate(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.hits[key]
	f.hits[key]++
	if n < len(f.plan[key]) {
		return f.plan[key][n]
	}
	return ""
}

func (f *stallingFinalStore) calls(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[key]
}

func (f *stallingFinalStore) do(ctx context.Context, key string, write func(context.Context) error) error {
	switch f.fate(key) {
	case "stall":
		<-ctx.Done()
		return ctx.Err()
	case "late":
		if err := write(context.Background()); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	// An ordinary write takes as long as it takes: on a loaded machine one can
	// pass the attempt's time limit, which adds a retry that no stall planned.
	return write(context.WithoutCancel(ctx))
}

func (f *stallingFinalStore) FinishChatMessage(ctx context.Context, m *store.ChatMessage) error {
	return f.do(ctx, "message "+m.Status, func(ctx context.Context) error { return f.real.FinishChatMessage(ctx, m) })
}

func (f *stallingFinalStore) FinishChatRun(ctx context.Context, id, status string) error {
	return f.do(ctx, "run "+status, func(ctx context.Context) error { return f.real.FinishChatRun(ctx, id, status) })
}

// A stop that lands while the database is stalled past the write timeout:
// the reply's "stopped" writes (message and run) time out twice, then once
// more after actually committing. The reply still ends Stopped, the retry
// after the committed write changes nothing visible, and the partial reply
// is billed exactly once with its usage on the message.
func TestChatStopRetriesTheStoppedWriteWhenTheStoreStalls(t *testing.T) {
	h, sess := chatHarness(t)
	fake := &stallingFinalStore{real: h.server.Store, hits: map[string]int{}, plan: map[string][]string{
		"message " + store.ChatStatusStopped: {"stall", "stall", "late"},
		"run " + store.ChatStatusStopped:     {"stall", "stall", "late"},
	}}
	// A short attempt stands in for the 5 s one: the store hangs past
	// whatever the timeout is, and only where the plan says so.
	h.server.chatFinal = chatFinalWrites{store: fake, attempt: 300 * time.Millisecond, budget: 60 * time.Second,
		backoff: 20 * time.Millisecond, maxWait: 100 * time.Millisecond}
	u := newStopUpstream(t, h, "stream")
	b := chatReplicaB(t, h)
	conv := chatConversationFor(t, h, sess, "test-model")
	sent := chatSend(t, h, sess, conv, map[string]any{"content": "Write a long story"})
	runID := sent["run_id"].(string)
	msgID := sent["assistant_message"].(map[string]any)["id"].(string)
	select {
	case <-u.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the reply never started streaming")
	}
	if rec := doOn(b, sess, http.MethodPost, "/api/v1/chat/runs/"+runID+"/stop"); rec.Code != http.StatusAccepted {
		t.Fatalf("stop on replica B: %d %s", rec.Code, rec.Body.String())
	}
	ctx := context.Background()
	// Done: the reply and the run are stopped and the usage is attached
	// (the reply's second final write, after the stalled first).
	var m *store.ChatMessage
	var run *store.ChatRun
	deadline := time.Now().Add(90 * time.Second)
	for {
		m, _ = h.store.ChatMessage(ctx, msgID)
		run, _ = h.store.ChatRun(ctx, sess.UserID, runID)
		if m != nil && run != nil && m.Status == store.ChatStatusStopped && run.Status == store.ChatStatusStopped && m.TokensOut > 0 {
			break
		}
		if time.Now().After(deadline) {
			ms, rs := "?", "?"
			if m != nil {
				ms = m.Status
			}
			if run != nil {
				rs = run.Status
			}
			t.Fatalf("after a stalled store the reply is %s, its run %s (message writes %d, run writes %d); want both stopped with usage",
				ms, rs, fake.calls("message stopped"), fake.calls("run stopped"))
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The run's second final write comes after the usage is on the message.
	settled, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if left := h.server.WaitChatReplies(settled); left != 0 {
		t.Fatalf("%d replies did not finish", left)
	}
	// Stalled, stalled, committed late, then the retry that landed; then
	// the write that adds the usage (and the run's second final write).
	if got := fake.calls("message " + store.ChatStatusStopped); got != 5 {
		t.Errorf("stopped message writes = %d, want 5 (3 timed out, the retry, the usage)", got)
	}
	if got := fake.calls("run " + store.ChatStatusStopped); got != 5 {
		t.Errorf("stopped run writes = %d, want 5", got)
	}
	text := h.server.chatDecrypt(m.ContentEnc)
	if !strings.Contains(text, "word0") || m.ErrorCode != "" {
		t.Fatalf("stopped reply = %q (error %q), want the partial text and no error", text, m.ErrorCode)
	}
	// Billed once: one usage event for the reply, and the message's footer
	// is exactly what was metered (not doubled by the retries).
	var mine []*store.UsageEvent
	for _, ev := range h.waitForUsageEvents(1) {
		if ev.RequestID == m.RequestID {
			mine = append(mine, ev)
		}
	}
	if len(mine) != 1 || mine[0].TokensOut <= 0 || mine[0].HTTPStatus != http.StatusOK {
		t.Fatalf("the stopped reply's usage = %d events %+v, want one 200 with its output tokens", len(mine), mine)
	}
	tot, err := h.store.ChatMessageUsage(ctx, msgID)
	if err != nil {
		t.Fatal(err)
	}
	if tot.Events != 1 || m.TokensOut != mine[0].TokensOut || m.TokensOut != tot.TokensOut || m.CostNano != tot.CostNano {
		t.Fatalf("reply footer %d tokens / %d nano, metered %+v (event %d tokens): want them equal",
			m.TokensOut, m.CostNano, tot, mine[0].TokensOut)
	}
	// Nothing later changes it (no stray retry still in flight).
	time.Sleep(500 * time.Millisecond)
	again, _ := h.store.ChatMessage(ctx, msgID)
	if again.Status != m.Status || again.ContentEnc != m.ContentEnc || again.TokensOut != m.TokensOut || again.CostNano != m.CostNano {
		t.Fatalf("the reply changed after it settled: %+v then %+v", m, again)
	}
}
