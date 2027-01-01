package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
)

// mixedMember is a pool member of any provider type.
type mixedMember struct {
	adapter, model, key string
	fn                  http.HandlerFunc
}

// mixedPool is a granted failover pool "qwen-pool" whose members are tried in
// the order given.
func mixedPool(t *testing.T, h *harness, ms ...mixedMember) (*store.ManagedModel, []*store.Model) {
	t.Helper()
	ctx := context.Background()
	var members []store.PoolMemberInput
	var models []*store.Model
	for i, m := range ms {
		srv := httptest.NewServer(m.fn)
		t.Cleanup(srv.Close)
		enc := ""
		if m.key != "" {
			var err error
			if enc, err = h.server.Cipher.Encrypt(m.key); err != nil {
				t.Fatal(err)
			}
		}
		up, err := h.store.CreateUpstream(ctx, fmt.Sprintf("m%d-%s", i, m.adapter), m.adapter, srv.URL, enc, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.UpsertDiscoveredModel(ctx, up.ID, m.model, []string{"chat"}); err != nil {
			t.Fatal(err)
		}
		all, _ := h.store.ListModels(ctx, store.ModelFilter{UpstreamID: up.ID})
		if err := h.store.SetModelStatus(ctx, all[0].ID, store.ModelEnabled); err != nil {
			t.Fatal(err)
		}
		models = append(models, all[0])
		members = append(members, store.PoolMemberInput{ModelID: all[0].ID, Priority: i})
	}
	mm, err := h.store.CreateManagedModel(ctx, "qwen-pool", "", members[0].ModelID, h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := h.store.NormalizePool(ctx, store.PoolInput{Policy: store.PoolPolicyFailover, Affinity: store.PoolAffinityOff, Members: members}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetManagedModelPool(ctx, mm.ID, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, mm.ID, store.ModelKindManaged, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	h.server.InvalidateResolvedModelCache(mm.Name)
	return mm, models
}

const poolReply = `{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`

func answersOK(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, poolReply)
}

func answers(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
}

// bedrockMember fails the test when it is sent anything.
func bedrockMember(t *testing.T) mixedMember {
	return mixedMember{adapter: "bedrock", model: "anthropic.claude-haiku-4-5-20251001-v1:0", key: "AKIAX:not-a-real-key", fn: func(http.ResponseWriter, *http.Request) {
		t.Error("Bedrock was sent a request it cannot carry")
	}}
}

const (
	poolTools   = `{"model":"qwen-pool","tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hi"}]}`
	poolPicture = `{"model":"qwen-pool","messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0K"}}]}]}`
	poolSearch  = `{"model":"qwen-pool","tools":[{"type":"web_search"}],"messages":[{"role":"user","content":"hi"}]}`
)

// A member that cannot carry a request is passed over while another can, and
// is not counted as failing.
func TestPoolPassesOverMemberThatCannotCarryTheRequest(t *testing.T) {
	claude := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}
	geminiOK := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`)
	}
	for name, c := range map[string]struct {
		path, body string
		cannot     func(*testing.T) mixedMember
		can        mixedMember
	}{
		"tools":    {"", poolTools, bedrockMember, mixedMember{adapter: "openai_compatible", model: "other", fn: answersOK}},
		"pictures": {"", poolPicture, bedrockMember, mixedMember{adapter: "openai_compatible", model: "other", fn: answersOK}},
		"web search at the provider": {"", poolSearch, func(*testing.T) mixedMember {
			return mixedMember{adapter: "vlm", model: "qwen", fn: answersOK}
		}, mixedMember{adapter: "anthropic", model: "claude-opus-5-6", fn: claude}},
		"Google's own tool on the Gemini API": {"/v1beta/models/qwen-pool:generateContent", `{"contents":[{"parts":[{"text":"hi"}]}],"tools":[{"google_search":{}}]}`, func(*testing.T) mixedMember {
			return mixedMember{adapter: "vlm", model: "qwen", fn: answersOK}
		}, mixedMember{adapter: "gemini", model: "gemini-3.8-flash", fn: geminiOK}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			// Four that cannot: being passed over does not use up the tries.
			members := []mixedMember{c.cannot(t), c.cannot(t), c.cannot(t), c.cannot(t), c.can}
			mm, models := mixedPool(t, h, members...)
			path := c.path
			if path == "" {
				path = "/v1/chat/completions"
			}
			for i := 0; i < 4; i++ {
				rec := postAs(h, path, c.body)
				if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get(headerPoolMember), c.can.model+"@") {
					t.Fatalf("request %d: %d from %q: %s", i+1, rec.Code, rec.Header().Get(headerPoolMember), rec.Body)
				}
				if got := rec.Header().Get(headerPoolReason); got == "retry" {
					t.Errorf("logged as a retry, but nothing failed")
				}
			}
			if !h.server.poolRegistry().Breaker(mm.ID, models[0].ID).OpenUntil().IsZero() {
				t.Error("the member that was passed over is out of service")
			}
			if ev := h.waitForUsageEvents(4); ev[0].PoolAttempts != 1 {
				t.Errorf("%d attempts logged, want 1", ev[0].PoolAttempts)
			}
		})
	}
}

// With no member that can carry the request the caller is told why. When one
// could but is down or busy, the caller is told that instead: trying again
// helps then, changing the request does not.
func TestPoolWithoutMemberForTheRequestSaysWhy(t *testing.T) {
	t.Run("none can", func(t *testing.T) {
		h := newHarness(t)
		mixedPool(t, h, bedrockMember(t), bedrockMember(t))
		rec := postAs(h, "/v1/chat/completions", poolTools)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Janus cannot send tools to a model on AWS Bedrock yet") {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
		if ev := h.waitForUsageEvents(1)[0]; ev.HTTPStatus != http.StatusBadRequest {
			t.Errorf("logged as %d", ev.HTTPStatus)
		}
	})
	for status, want := range map[int]int{503: http.StatusServiceUnavailable, 429: http.StatusTooManyRequests} {
		t.Run(fmt.Sprintf("the one that can answers %d", status), func(t *testing.T) {
			h := newHarness(t)
			_, models := mixedPool(t, h, mixedMember{adapter: "openai_compatible", model: "other", fn: answers(status)}, bedrockMember(t))
			rec := postAs(h, "/v1/chat/completions", poolTools)
			if rec.Code != want || strings.Contains(rec.Body.String(), "Bedrock") {
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
			if ev := h.waitForUsageEvents(1)[0]; ev.HTTPStatus != want || ev.ModelID != models[0].ID {
				t.Errorf("logged as %d by %s", ev.HTTPStatus, ev.ModelName)
			}
		})
	}
}

// A recovering member that is passed over keeps its trial for a request it can
// carry.
func TestPassedOverMemberKeepsItsTrial(t *testing.T) {
	h := newHarness(t)
	mm, models := mixedPool(t, h, bedrockMember(t), mixedMember{adapter: "openai_compatible", model: "other", fn: answersOK})
	b := openThenCoolDown(h, mm.ID, models[0].ID)
	if rec := postAs(h, "/v1/chat/completions", poolTools); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if b.OpenUntil().IsZero() || !b.Healthy(time.Now()) {
		t.Error("being passed over decided or used up the trial")
	}
}

func serviceAccountKey(t *testing.T, tokenURI string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]string{"client_email": "a@example.com", "token_uri": tokenURI,
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A Vertex member whose Google sign-in fails is a member that is down: the
// next one serves, and it is taken out like any other.
func TestPoolMovesOnWhenVertexCannotSignIn(t *testing.T) {
	h := newHarness(t)
	var asked atomic.Int32
	login := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer login.Close()
	mm, models := mixedPool(t, h,
		mixedMember{adapter: "vertex", model: "gemini-3.8-flash", key: serviceAccountKey(t, login.URL), fn: answersOK},
		mixedMember{adapter: "openai_compatible", model: "other", fn: answersOK})
	b := h.server.poolRegistry().Breaker(mm.ID, models[0].ID)
	b.Base = time.Hour
	for i := 0; i < 6; i++ {
		rec := postAs(h, "/v1/chat/completions", `{"model":"qwen-pool","messages":[{"role":"user","content":"hi"}]}`)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get(headerPoolMember), "other@") {
			t.Fatalf("request %d: %d %s", i+1, rec.Code, rec.Body)
		}
	}
	if b.OpenUntil().IsZero() || asked.Load() != int32(b.Threshold) {
		t.Errorf("Google was asked %d times; the member is out until %v", asked.Load(), b.OpenUntil())
	}
}

// Requests that fail together are one outage: 5 seconds, as documented. One
// that goes on is noticed by the trial after it.
func TestPoolMemberIsOutFiveSecondsAfterOneBlip(t *testing.T) {
	h := newHarness(t)
	const burst = 18
	var arrived sync.WaitGroup
	arrived.Add(burst)
	var down atomic.Bool
	down.Store(true)
	engine := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if down.Load() {
			arrived.Done()
			arrived.Wait() // all are running, then the engine restarts
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		answersOK(w, r)
	}
	mm, models := mixedPool(t, h, mixedMember{adapter: "vlm", model: "qwen", fn: engine}, mixedMember{adapter: "vlm", model: "qwen", fn: answersOK})
	started := time.Now()
	var done sync.WaitGroup
	for i := 0; i < burst; i++ {
		done.Add(1)
		go func() {
			defer done.Done()
			postAs(h, "/v1/chat/completions", `{"model":"qwen-pool","messages":[{"role":"user","content":"hi"}]}`)
		}()
	}
	done.Wait()
	out := h.server.poolRegistry().Breaker(mm.ID, models[0].ID).OpenUntil()
	if out.IsZero() {
		t.Fatal("an engine that fails 18 requests stays in service")
	}
	if ended := time.Now(); out.After(ended.Add(5*time.Second)) || out.Before(started.Add(5*time.Second)) {
		t.Errorf("one blip takes the member out for %v", out.Sub(ended))
	}
}

// Every member is sent what the caller asked for, fitted to that member: what
// the first one refuses is not taken away from the next.
func TestNextPoolMemberGetsTheCallersSettings(t *testing.T) {
	h := newHarness(t)
	var down atomic.Bool
	refuse := func(w http.ResponseWriter, param, msg string) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "type": "invalid_request_error", "param": param, "code": "unsupported_value"}})
	}
	first := func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case down.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		case strings.Contains(string(b), `"temperature"`):
			refuse(w, "temperature", "Unsupported value: 'temperature' does not support 0.2 with this model. Only the default (1) value is supported.")
		case strings.Contains(string(b), `"minimal"`):
			refuse(w, "reasoning_effort", "Unsupported value: 'reasoning_effort' does not support 'minimal' with this model. Supported values are: 'low', 'medium', 'high', and 'xhigh'.")
		default:
			answersOK(w, r)
		}
	}
	var got string
	second := func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		answersOK(w, r)
	}
	mixedPool(t, h, mixedMember{adapter: "openai_compatible", model: "gpt-a", fn: first}, mixedMember{adapter: "openai_compatible", model: "other-b", fn: second})
	const asked = `{"model":"qwen-pool","temperature":0.2,"reasoning_effort":"minimal","messages":[{"role":"user","content":"hi"}]}`
	// The first request teaches Janus what the first model refuses.
	if rec := postAs(h, "/v1/chat/completions", asked); rec.Code != http.StatusOK || rec.Header().Get(headerReasoningAdjusted) == "" {
		t.Fatalf("%d, adjusted %q: %s", rec.Code, rec.Header().Get(headerReasoningAdjusted), rec.Body)
	}
	down.Store(true)
	rec := postAs(h, "/v1/chat/completions", asked)
	if want := strings.Replace(asked, "qwen-pool", "other-b", 1); rec.Code != http.StatusOK || !sameJSON(t, got, want) {
		t.Errorf("%d; the second member was sent %s, want %s", rec.Code, got, want)
	}
	if adjusted := rec.Header().Get(headerReasoningAdjusted); adjusted != "" {
		t.Errorf("nothing was changed for the member that served, but the caller is told %q", adjusted)
	}
}

func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	p, _ := json.Marshal(x)
	q, _ := json.Marshal(y)
	return string(p) == string(q)
}

// The sign-in address of a member that cannot sign in stays out of the stored
// reason and the log, as the address of one that does not answer does.
func TestPoolMemberThatCannotSignInKeepsItsAddressOutOfTheLog(t *testing.T) {
	h := newHarness(t)
	var log syncBuffer
	h.server.Logger = slog.New(slog.NewJSONHandler(&log, nil))
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	mixedPool(t, h,
		mixedMember{adapter: "vertex", model: "gemini-3.8-flash", key: serviceAccountKey(t, gone.URL+"/blueberry"), fn: answersOK},
		mixedMember{adapter: "openai_compatible", model: "other", fn: answersOK})
	for range 6 {
		if rec := postAs(h, "/v1/chat/completions", `{"model":"qwen-pool","messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	h.server.pending.Wait(context.Background())
	out, err := h.store.PoolMemberEjections(context.Background(), time.Now().UTC())
	if err != nil || len(out) != 1 {
		t.Fatalf("ejections %+v, %v", out, err)
	}
	if !strings.HasPrefix(out[0].Reason, "not ready: ") || strings.Contains(out[0].Reason, "blueberry") {
		t.Errorf("stored reason %q", out[0].Reason)
	}
	for line := range strings.SplitSeq(log.String(), "\n") {
		if strings.Contains(line, "pool member ejected") && strings.Contains(line, "blueberry") {
			t.Errorf("logged %s", line)
		}
	}
}

// A chat reply's thinking effort was raised for a member whose provider does
// not search with the one chosen. The next member gets the chosen one, and
// the request log does not say that it was changed.
func TestNextPoolMemberDoesNotInheritTheRaisedEffort(t *testing.T) {
	s := &Server{}
	first := &store.Upstream{AdapterType: "openai_compatible", BaseURL: "https://api.openai.com/v1"}
	next := &store.Upstream{AdapterType: "openai_compatible", BaseURL: "http://engine.example:8000"}
	s.chatRT().searchEffort.Store([2]string{"m1", "minimal"}, chatSearchEffort{use: "low", at: time.Now()})
	turn := &chatSearchTurn{Provider: true, Janus: true}
	asSent := []byte(`{"model":"x","reasoning_effort":"minimal","tools":[{"type":"web_fetch"}],"messages":[]}`)
	effort := func(body []byte) string {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		return subscription.RequestedEffort(m)
	}
	got := effort(s.placeChatSearch(turn, asSent, first, &store.Model{ID: "m1"}, "", false))
	if fit, ok := turn.raised(); got != "low" || !ok || fit.sent != "low" {
		t.Fatalf("the first member got %q, noted %+v %v", got, fit, ok)
	}
	got = effort(s.placeChatSearch(turn, asSent, next, &store.Model{ID: "m2"}, "", true))
	if fit, ok := turn.raised(); got != "minimal" || ok || !turn.readerGiven() {
		t.Errorf("the next member got %q, noted %+v %v, reader %v", got, fit, ok, turn.readerGiven())
	}
	s.placeChatSearch(turn, []byte(`{"model":"x","messages":[]}`), next, &store.Model{ID: "m2"}, "", true)
	if turn.readerGiven() {
		t.Error("a request without the page reader is taken for one that has it")
	}
}
