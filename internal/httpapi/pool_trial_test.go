package httpapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/balancer"
)

func openThenCoolDown(h *harness, poolID, modelID string) *balancer.Breaker {
	b := h.server.poolRegistry().Breaker(poolID, modelID)
	b.Base = time.Millisecond
	for i := 0; i < b.Threshold; i++ {
		b.Failure(time.Now())
	}
	time.Sleep(5 * time.Millisecond) // the cooldown is over
	return b
}

// A member whose cooldown is over must get traffic again, even when the
// first request after the cooldown happens to go to another member.
func TestPoolMemberReturnsAfterCooldownWhenAnotherIsPicked(t *testing.T) {
	h := newHarness(t)
	mm, engines := seedPool(t, h, "round_robin", "off", "a", "b")
	for i, m := range mm.Pool.Members {
		t.Run(m.ModelID, func(t *testing.T) {
			openThenCoolDown(h, mm.ID, m.ModelID)
			before := engines[i].count()
			for n := 0; n < 40; n++ {
				if rec := h.chatPool(t, fmt.Sprintf("q%d", n), nil); rec.Code != 200 {
					t.Fatalf("status %d", rec.Code)
				}
			}
			if got := engines[i].count() - before; got == 0 {
				t.Errorf("member %d answered 0 of 40 requests after its cooldown; healthy=%v", i, h.server.poolRegistry().Breaker(mm.ID, m.ModelID).Healthy(time.Now().Add(24*time.Hour)))
			}
		})
	}
}

// Opening the admin health panel must not take a member out.
func TestPoolHealthPanelDoesNotTakeTheTrial(t *testing.T) {
	h := newHarness(t)
	mm, _ := seedPool(t, h, "round_robin", "off", "a", "b")
	for _, m := range mm.Pool.Members {
		openThenCoolDown(h, mm.ID, m.ModelID)
	}
	rc := chi.NewRouteContext()
	rc.URLParams.Add("id", mm.ID)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	panel := httptest.NewRecorder()
	h.server.handlePoolHealth(panel, req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rc)))
	if panel.Code != http.StatusOK || strings.Contains(panel.Body.String(), `"ejected"`) {
		t.Errorf("health panel %d: %s", panel.Code, panel.Body.String())
	}
	if rec := h.chatPool(t, "hello", nil); rec.Code != 200 {
		t.Errorf("both engines are up, the pool answers %d: %s", rec.Code, rec.Body.String())
	}
}

// A trial that ends in a 429 or a plain 500 must not hold the trial forever.
func TestPoolTrialWithoutVerdictIsGivenBack(t *testing.T) {
	for _, code := range []int{429, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			h := newHarness(t)
			mm, engines := seedPool(t, h, "round_robin", "off", "a", "b")
			real := engines[0].srv.Config.Handler
			bad := true
			engines[0].srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if bad && r.URL.Path == "/v1/chat/completions" {
					w.WriteHeader(code)
					return
				}
				real.ServeHTTP(w, r)
			})
			// only member a is servable: b's breaker is open for long
			bb := h.server.poolRegistry().Breaker(mm.ID, mm.Pool.Members[1].ModelID)
			bb.Base = time.Hour
			for i := 0; i < 3; i++ {
				bb.Failure(time.Now())
			}
			a := openThenCoolDown(h, mm.ID, mm.Pool.Members[0].ModelID)
			rec := h.chatPool(t, "one", nil)
			bad = false
			if !a.Healthy(time.Now().Add(24 * time.Hour)) {
				rec2 := h.chatPool(t, "two", nil)
				t.Errorf("trial answered %d; member still out a day later; next request: %d", rec.Code, rec2.Code)
			}
		})
	}
}

// A caller who hangs up during the trial says nothing about the member.
func TestPoolTrialIsGivenBackWhenTheCallerHangsUp(t *testing.T) {
	h := newHarness(t)
	mm, engines := seedPool(t, h, "round_robin", "off", "a", "b")
	// Only member a can be picked: b's breaker is open for long.
	other := h.server.poolRegistry().Breaker(mm.ID, mm.Pool.Members[1].ModelID)
	other.Base = time.Hour
	for i := 0; i < other.Threshold; i++ {
		other.Failure(time.Now())
	}
	ctx, cancel := context.WithCancel(context.Background())
	engines[0].srv.Config.Handler = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // the server notices a lost caller only after this
		cancel()
		<-r.Context().Done()
	})
	b := openThenCoolDown(h, mm.ID, mm.Pool.Members[0].ModelID)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"qwen-pool","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.token)
	h.handler.ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))
	if ctx.Err() == nil {
		t.Fatal("the request never reached the recovering member")
	}
	if !b.Healthy(time.Now()) {
		t.Error("the member is still held out by a trial nobody will report on")
	}
}
