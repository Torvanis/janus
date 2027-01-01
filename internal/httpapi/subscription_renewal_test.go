package httpapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// Two replicas renew one plan sign-in at the same moment. The vendor takes
// the refresh token once: the replica that lost must use the winner's
// tokens, not disconnect the plan.
func TestLosingARenewalRaceKeepsThePlan(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fake := newFakeXAI(t)
	sess, err := h.server.Sessions.Create(ctx, h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.enableXAISubscriptions(t, sess, true)
	id, _ := h.connectXAI(t, sess)
	if id == "" {
		t.Fatal("not connected")
	}
	if rec := h.selectModels(t, sess, id, "grok-test"); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	_ = h.store.ExpireSubscriptionAccess(ctx, id)
	inner, done := fake.srv.Config.Handler, false
	fake.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if !done && strings.Contains(string(body), "grant_type=refresh_token") {
			done = true
			// The other replica's renewal reached the vendor first.
			conn, _ := h.store.SubscriptionByID(ctx, id)
			fake.mu.Lock()
			fake.mint()
			a, _ := h.server.Cipher.Encrypt(fake.liveAccess)
			b, _ := h.server.Cipher.Encrypt(fake.liveRefresh)
			fake.mu.Unlock()
			if won, err := h.store.RotateSubscriptionTokens(ctx, id, conn.EncryptedRefreshToken(), a, b, time.Now().Add(time.Hour)); !won || err != nil {
				t.Errorf("the other replica did not win: %v %v", won, err)
			}
		}
		inner.ServeHTTP(w, r)
	})
	rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "my/xai/grok-test", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	c, _ := h.store.SubscriptionByID(ctx, id)
	if !done {
		t.Fatal("no refresh happened")
	}
	if rec.Code != 200 || c.Status != store.SubscriptionActive {
		t.Errorf("the stored tokens are good; request: %d; connection: %s %q", rec.Code, c.Status, c.LastError)
	}
}

// The caller presses stop while the sign-in is being renewed. The vendor
// has already swapped the refresh token, so the new one must be kept.
func TestStopDuringRenewalKeepsThePlan(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fake := newFakeXAI(t)
	sess, err := h.server.Sessions.Create(ctx, h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.enableXAISubscriptions(t, sess, true)
	id, _ := h.connectXAI(t, sess)
	if rec := h.selectModels(t, sess, id, "grok-test"); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	_ = h.store.ExpireSubscriptionAccess(ctx, id)
	const chat = `{"model":"my/xai/grok-test","messages":[{"role":"user","content":"hi"}]}`
	stopped, stop := context.WithCancel(ctx)
	inner, swapped := fake.srv.Config.Handler, make(chan struct{})
	var renewals atomic.Int32
	fake.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if strings.Contains(string(body), "grant_type=refresh_token") && renewals.Add(1) == 1 {
			defer close(swapped)
			stop()
			time.Sleep(200 * time.Millisecond)
		}
		inner.ServeHTTP(w, r)
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(chat)).WithContext(stopped)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.token)
	h.handler.ServeHTTP(httptest.NewRecorder(), req)
	select {
	case <-swapped: // from here on the vendor refuses the old refresh token
	case <-time.After(10 * time.Second):
		t.Fatal("the sign-in was never renewed")
	}
	rec := postAs(h, "/v1/chat/completions", chat)
	c, _ := h.store.SubscriptionByID(ctx, id)
	if rec.Code != 200 || c.Status != store.SubscriptionActive {
		t.Errorf("next request: %d; connection %s %q", rec.Code, c.Status, c.LastError)
	}
}
