package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// searchProvider is one provider that searches the web itself, as Janus's
// adapter for it sees the stream: the searches, an answer, and the events
// that end it.
type searchProvider struct {
	name, kind, url string // url "": the fake's own address
	path            string // what the caller asks
	searches        []string
	end             []string
	fee             int64 // of all searches
}

func searchProviders() []searchProvider {
	var done, items []string
	for i := range 3 {
		item := fmt.Sprintf(`{"id":"ws_%d","type":"web_search_call","status":"completed","action":{"type":"search","query":"tides %d"}}`, i, i)
		items = append(items, item)
		done = append(done, fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, item))
	}
	said := `{"type":"response.output_text.delta","item_id":"m","delta":"High tide is at noon."}`
	completed := func(usage string) []string {
		return []string{`{"type":"response.completed","response":{"id":"r","status":"completed","output":[` + strings.Join(items, ",") + `],"usage":{"input_tokens":20,"output_tokens":9` + usage + `}}}`}
	}
	claude := []string{`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"searcher","content":[],"usage":{"input_tokens":25,"output_tokens":1}}}`}
	var google []string
	for i := range 3 {
		claude = append(claude, fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"web_search_tool_result","tool_use_id":"s%d","content":[{"type":"web_search_result","url":"https://a.example/","title":"A"}]}}`, i, i))
		google = append(google, fmt.Sprintf(`{"candidates":[{"content":{"parts":[{"toolCall":{"toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["tides %d"]},"id":"g%d"}},{"toolResponse":{"toolType":"GOOGLE_SEARCH_WEB","id":"g%d"}}]}}],"usageMetadata":{"promptTokenCount":10}}`, i, i, i))
	}
	claude = append(claude, `{"type":"content_block_start","index":3,"content_block":{"type":"text","text":""}}`, `{"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"High tide is at noon."}}`)
	google = append(google, `{"candidates":[{"content":{"parts":[{"text":"High tide is at noon."}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6}}`)
	return []searchProvider{
		{"OpenAI Responses", "openai_compatible", "https://api.openai.com/v1", "/v1/responses", append(done, said), completed(""), 30_000_000},
		// xAI quotes the whole cost at the end: $0.0151 here.
		{"xAI", "openai_compatible", "https://api.x.ai/v1", "/v1/chat/completions", append(done, said), completed(`,"cost_in_usd_ticks":151000000`), 15_000_000},
		{"Claude", "anthropic", "", "/v1/chat/completions", claude, []string{`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9,"server_tool_use":{"web_search_requests":3}}}`, `{"type":"message_stop"}`}, 30_000_000},
		{"Gemini", "gemini", "", "/v1/chat/completions", google, []string{`{"candidates":[{"content":{"parts":[{"text":""}]},"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["tides 0","tides 1","tides 2"]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6}}`}, 42_000_000},
	}
}

// serveSearches makes p's fake the upstream of a model "searcher". after runs
// when the searches and the answer are sent.
func serveSearches(t *testing.T, p searchProvider, after func(w http.ResponseWriter, r *http.Request, send func(...string))) *harness {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()
	fake := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(frames ...string) {
			for _, f := range frames {
				var kind struct {
					Type string `json:"type"`
				}
				_ = json.Unmarshal([]byte(f), &kind)
				if kind.Type != "" {
					fmt.Fprintf(w, "event: %s\n", kind.Type)
				}
				fmt.Fprintf(w, "data: %s\n\n", f)
			}
			w.(http.Flusher).Flush()
		}
		send(p.searches...)
		after(w, r, send)
	})
	address := p.url
	var srv *httptest.Server
	if address == "" {
		srv = httptest.NewServer(fake)
		address = srv.URL
		if p.kind == "gemini" {
			address += "/v1beta/openai"
		}
	} else {
		srv = httptest.NewTLSServer(fake)
		h.server.upstreamClient.Store(&upstreamClientState{timeouts: h.server.effectiveUpstreamTimeouts(ctx), client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			},
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test fake behind a fixed address
		}}})
	}
	t.Cleanup(srv.Close)
	up, err := h.store.CreateUpstream(ctx, "searches", p.kind, address, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertDiscoveredModel(ctx, up.ID, "searcher", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	m, err := h.store.ModelByUpstreamAndName(ctx, up.ID, "searcher")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetModelRates(ctx, m.ID, store.RateCard{RateInNano: usage.NanoPerUSD, RateOutNano: usage.NanoPerUSD, EffectiveFrom: time.Now().UTC().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetModelStatus(ctx, m.ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, m.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	return h
}

func (p searchProvider) ask() map[string]any {
	body := map[string]any{"model": "searcher", "stream": true, "tools": []any{map[string]any{"type": "web_search"},
		map[string]any{"type": "function", "function": map[string]any{"name": "f", "parameters": map[string]any{"type": "object"}}}}}
	if p.path == "/v1/responses" {
		body["input"], body["tools"] = "When is high tide?", []any{map[string]any{"type": "web_search"}}
	} else {
		body["messages"] = []map[string]string{{"role": "user", "content": "When is high tide?"}}
	}
	return body
}

// Three searches cost the same whether the reply came to its end, the
// provider broke off or the caller hung up, and are never billed twice.
func TestSearchFeesOfAStoppedReplyAreBilled(t *testing.T) {
	check := func(t *testing.T, h *harness, p searchProvider, quoted int64) {
		t.Helper()
		ev := h.waitForUsageEvents(1)[0]
		if ev.BillingDetail == nil || ev.BillingDetail.Searches != 3 {
			t.Errorf("the row shows %+v, want three searches", ev.BillingDetail)
		}
		low, high := p.fee+1, p.fee+100_000 // the fee and a few tokens
		if quoted > 0 {
			low, high = quoted, quoted
		}
		if ev.CostNano < low || ev.CostNano > high {
			t.Errorf("billed $%.6f, want $%.6f to $%.6f (mode %s, code %q)", usage.USD(ev.CostNano), usage.USD(low), usage.USD(high), ev.AccountingMode, ev.ErrorCode)
		}
	}
	for _, p := range searchProviders() {
		t.Run(p.name+"/finished", func(t *testing.T) {
			h := serveSearches(t, p, func(_ http.ResponseWriter, _ *http.Request, send func(...string)) { send(p.end...) })
			if rec := h.do(http.MethodPost, p.path, p.ask()); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			quoted := int64(0)
			if p.name == "xAI" {
				quoted = 15_100_000
			}
			check(t, h, p, quoted)
		})
		t.Run(p.name+"/the provider broke off", func(t *testing.T) {
			h := serveSearches(t, p, func(http.ResponseWriter, *http.Request, func(...string)) {})
			if rec := h.do(http.MethodPost, p.path, p.ask()); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			check(t, h, p, 0)
		})
		t.Run(p.name+"/the caller hung up", func(t *testing.T) {
			h := serveSearches(t, p, func(_ http.ResponseWriter, r *http.Request, _ func(...string)) { <-r.Context().Done() })
			front := httptest.NewServer(h.handler)
			defer front.Close()
			ctx, hangUp := context.WithTimeout(context.Background(), time.Minute)
			defer hangUp()
			raw, _ := json.Marshal(p.ask())
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+p.path, bytes.NewReader(raw))
			req.Header.Set("Authorization", "Bearer "+h.token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			lines := bufio.NewScanner(resp.Body)
			heard := false
			for !heard && lines.Scan() {
				heard = strings.Contains(lines.Text(), "High tide")
			}
			if !heard {
				t.Fatalf("the answer never came: %v", lines.Err())
			}
			hangUp()
			check(t, h, p, 0)
		})
	}
}
