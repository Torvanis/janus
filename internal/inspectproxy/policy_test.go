package inspectproxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// fakeKey stands in for a secret a prompt carries; it must never reach a
// record, a log or a block message.
const fakeKey = "AKIAFAKEPROXYTEST0001"

// fakePolicy blocks bodies containing fakeKey (as the secrets check would)
// and records what it was asked.
type fakePolicy struct {
	mu    sync.Mutex
	calls []PolicyRequest
	err   error
	wait  bool // block until the check's context ends
}

func (f *fakePolicy) Check(ctx context.Context, req PolicyRequest) (PolicyDecision, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	if f.wait {
		<-ctx.Done()
		return PolicyDecision{}, ctx.Err()
	}
	if f.err != nil {
		return PolicyDecision{}, f.err
	}
	if bytes.Contains(req.Body, []byte(fakeKey)) {
		return PolicyDecision{Block: true, Reason: "secrets",
			Message: "This request was declined by your organization's security policy. (check: secrets)"}, nil
	}
	return PolicyDecision{}, nil
}

func (f *fakePolicy) seen() []PolicyRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// countingUpstream records every request that reaches it.
type countingUpstream struct {
	srv  *httptest.Server
	hits atomic.Int64
	mu   sync.Mutex
	last upstreamRecord
}

func newCountingUpstream(t *testing.T, reply func(w http.ResponseWriter)) *countingUpstream {
	t.Helper()
	u := &countingUpstream{}
	u.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.hits.Add(1)
		u.mu.Lock()
		u.last = upstreamRecord{r.Method, r.RequestURI, r.Host, r.Header.Clone(), sum(body)}
		u.mu.Unlock()
		reply(w)
	}))
	u.srv.EnableHTTP2 = true
	u.srv.StartTLS()
	t.Cleanup(u.srv.Close)
	return u
}

func jsonReply(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, messagesJSON)
}

func secretBody(stream bool) []byte {
	b, _ := json.Marshal(map[string]any{
		"model": "claude-opus-5-5", "stream": stream, "max_tokens": 1024,
		"system": []map[string]any{{"type": "text", "text": "You are Claude Code."}},
		"messages": []map[string]any{{"role": "user", "content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "toolu_1", "content": "AWS_ACCESS_KEY_ID=" + fakeKey},
		}}},
	})
	return b
}

func policyRig(t *testing.T, up *countingUpstream, pol Policy, failOpen bool, hosts ...string) *rig {
	t.Helper()
	if len(hosts) == 0 {
		hosts = []string{"api.anthropic.com"}
	}
	return newRig(t, up.srv, func(o *Options) {
		o.Policy, o.FailOpen, o.Hosts = pol, failOpen, hosts
	})
}

func TestPolicyAllowKeepsRelayByteIdentical(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("h2=%t", h2), func(t *testing.T) {
			up := newCountingUpstream(t, jsonReply)
			pol := &fakePolicy{}
			r := policyRig(t, up, pol, false)
			body := []byte(fmt.Sprintf(claudeCodeBody, false))
			req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", bytes.NewReader(body))
			req.Header = clientHeaders(vendorToken)
			resp, err := r.client(h2).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 200 || sum(got) != sum([]byte(messagesJSON)) {
				t.Fatalf("response changed: %d %q", resp.StatusCode, got)
			}
			up.mu.Lock()
			seen := up.last
			up.mu.Unlock()
			if up.hits.Load() != 1 || seen.bodySum != sum(body) || seen.requestURI != "/v1/messages?beta=true" {
				t.Fatalf("upstream saw %+v (hits %d)", seen, up.hits.Load())
			}
			want := clientHeaders(vendorToken)
			if !slices.Equal(headerKeys(seen.header), headerKeys(want)) {
				t.Fatalf("header set changed:\n got %v\nwant %v", headerKeys(seen.header), headerKeys(want))
			}
			for k, v := range want {
				if !slices.Equal(seen.header[k], v) {
					t.Fatalf("header %s changed", k)
				}
			}
			calls := pol.seen()
			if len(calls) != 1 || !bytes.Equal(calls[0].Body, body) || calls[0].Model != "claude-opus-5-5" ||
				calls[0].Provider != "anthropic" || calls[0].Principal.UserID != "user-1" || calls[0].EventID == "" || calls[0].Incomplete {
				t.Fatalf("policy asked %+v", calls)
			}
			ev := r.rec.next(t)
			if ev.Decision != store.InspectDecisionAllow || ev.PolicyReason != "" || ev.HTTPStatus != 200 ||
				ev.ID != calls[0].EventID || ev.RequestBytes != int64(len(body)) || ev.TokensOut != 7 {
				t.Fatalf("event = %+v", ev)
			}
		})
	}
}

func TestPolicyBlockAnswersNativelyAndNeverDialsUpstream(t *testing.T) {
	cases := []struct {
		name, host, path string
		body             []byte
		want             string
		status           int
	}{
		{"anthropic streaming", "api.anthropic.com", "/v1/messages", secretBody(true),
			`{"error":{"message":"Blocked by Janus: This request was declined by your organization's security policy. (check: secrets)","type":"permission_error"},"type":"error"}`, 451},
		{"codex responses", "chatgpt.com", "/backend-api/codex/responses",
			[]byte(`{"model":"gpt-5.5-codex","stream":true,"input":[{"role":"user","content":[{"type":"input_text","text":"key ` + fakeKey + `"}]}]}`),
			`{"error":{"code":"janus_policy_block","message":"Blocked by Janus: This request was declined by your organization's security policy. (check: secrets)","type":"permission_error"}}`, 400},
		{"openai chat", "api.openai.com", "/v1/chat/completions",
			[]byte(`{"model":"gpt-5","messages":[{"role":"user","content":"key ` + fakeKey + `"}]}`),
			`{"error":{"code":"janus_policy_block","message":"Blocked by Janus: This request was declined by your organization's security policy. (check: secrets)","type":"permission_error"}}`, 400},
		{"gemini", "generativelanguage.googleapis.com", "/v1beta/models/gemini-3-pro:streamGenerateContent",
			[]byte(`{"contents":[{"role":"user","parts":[{"text":"key ` + fakeKey + `"}]}]}`),
			`{"error":{"code":403,"message":"Blocked by Janus: This request was declined by your organization's security policy. (check: secrets)","status":"PERMISSION_DENIED"}}`, 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up := newCountingUpstream(t, jsonReply)
			pol := &fakePolicy{}
			r := policyRig(t, up, pol, false, c.host)
			req, _ := http.NewRequest(http.MethodPost, "https://"+c.host+c.path, bytes.NewReader(c.body))
			req.Header = clientHeaders(vendorToken)
			resp, err := r.client(true).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != c.status || resp.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("status %d type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
			}
			// Compare as canonical JSON (key order is not part of the shape).
			var gotV, wantV any
			if json.Unmarshal(got, &gotV) != nil || json.Unmarshal([]byte(c.want), &wantV) != nil {
				t.Fatalf("not JSON: %s", got)
			}
			gb, _ := json.Marshal(gotV)
			wb, _ := json.Marshal(wantV)
			if !bytes.Equal(gb, wb) {
				t.Fatalf("block body\n got %s\nwant %s", gb, wb)
			}
			if up.hits.Load() != 0 {
				t.Fatal("a blocked request reached the upstream")
			}
			ev := r.rec.next(t)
			if ev.HTTPStatus != c.status || ev.Decision != store.InspectDecisionBlock || ev.PolicyReason != "secrets" ||
				ev.RequestBytes != int64(len(c.body)) || ev.ResponseBytes != 0 || ev.UsageReported {
				t.Fatalf("event = %+v", ev)
			}
			raw, _ := json.Marshal(ev)
			for where, s := range map[string]string{"record": string(raw), "logs": r.logs.String(), "block body": string(got)} {
				if strings.Contains(s, fakeKey) {
					t.Fatalf("%s contains the matched secret", where)
				}
				assertNoSecrets(t, where, s)
			}
		})
	}
}

func TestPolicyFailMode(t *testing.T) {
	for _, c := range []struct {
		name     string
		pol      *fakePolicy
		failOpen bool
	}{
		{"error closed", &fakePolicy{err: errors.New("database is down")}, false},
		{"error open", &fakePolicy{err: errors.New("database is down")}, true},
		{"timeout closed", &fakePolicy{wait: true}, false},
		{"timeout open", &fakePolicy{wait: true}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			up := newCountingUpstream(t, jsonReply)
			r := policyRig(t, up, c.pol, c.failOpen)
			r.proxy.policyTimeout = 100 * time.Millisecond
			body := []byte(fmt.Sprintf(claudeCodeBody, false))
			req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
			req.Header = clientHeaders(vendorToken)
			resp, err := r.client(false).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			ev := r.rec.next(t)
			if c.failOpen {
				if resp.StatusCode != 200 || up.hits.Load() != 1 || sum(got) != sum([]byte(messagesJSON)) {
					t.Fatalf("fail open must forward: %d hits=%d", resp.StatusCode, up.hits.Load())
				}
				if ev.Decision != store.InspectDecisionError || ev.PolicyReason != "policy_check_unavailable" || ev.HTTPStatus != 200 {
					t.Fatalf("event = %+v", ev)
				}
				return
			}
			want := `{"type":"error","error":{"type":"permission_error","message":"Blocked by Janus: policy check unavailable"}}`
			if resp.StatusCode != 451 || string(got) != want && !jsonEqual(got, []byte(want)) {
				t.Fatalf("fail closed: %d %s", resp.StatusCode, got)
			}
			if up.hits.Load() != 0 {
				t.Fatal("fail closed reached the upstream")
			}
			if ev.Decision != store.InspectDecisionBlock || ev.PolicyReason != "policy_check_unavailable" || ev.HTTPStatus != 451 {
				t.Fatalf("event = %+v", ev)
			}
			if strings.Contains(string(got), "database") {
				t.Fatal("the internal error reached the client")
			}
		})
	}
}

func jsonEqual(a, b []byte) bool {
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	ab, _ := json.Marshal(av)
	bb, _ := json.Marshal(bv)
	return bytes.Equal(ab, bb)
}

func TestPolicySkipsUnrecognizedRequests(t *testing.T) {
	up := newCountingUpstream(t, jsonReply)
	pol := &fakePolicy{err: errors.New("must not be called")}
	r := policyRig(t, up, pol, false)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/models"},
		{http.MethodPost, "/v1/messages/count_tokens"},
		{http.MethodPost, "/api/event_logging/batch"},
	} {
		var body io.Reader
		if c.method == http.MethodPost {
			body = bytes.NewReader(secretBody(false))
		}
		req, _ := http.NewRequest(c.method, "https://api.anthropic.com"+c.path, body)
		req.Header = clientHeaders(vendorToken)
		resp, err := r.client(false).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s %s: %d", c.method, c.path, resp.StatusCode)
		}
	}
	if up.hits.Load() != 3 || len(pol.seen()) != 0 {
		t.Fatalf("hits=%d policy calls=%d", up.hits.Load(), len(pol.seen()))
	}
}

func TestPolicySeesDecodedBodyUpstreamGetsEncoded(t *testing.T) {
	up := newCountingUpstream(t, jsonReply)
	pol := &fakePolicy{}
	r := policyRig(t, up, pol, false)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(secretBody(false))
	_ = zw.Close()
	req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(gz.Bytes()))
	req.Header = clientHeaders(vendorToken)
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := r.client(false).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 451 || up.hits.Load() != 0 {
		t.Fatalf("a gzip-encoded secret must be read and blocked: %d hits=%d", resp.StatusCode, up.hits.Load())
	}
	if calls := pol.seen(); len(calls) != 1 || !bytes.Equal(calls[0].Body, secretBody(false)) {
		t.Fatal("policy did not see the decoded body")
	}

	// Clean and encoded: forwarded as the client's gzip bytes.
	gz.Reset()
	zw = gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(fmt.Sprintf(claudeCodeBody, false)))
	_ = zw.Close()
	req, _ = http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(gz.Bytes()))
	req.Header = clientHeaders(vendorToken)
	req.Header.Set("Content-Encoding", "gzip")
	resp, err = r.client(false).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	up.mu.Lock()
	defer up.mu.Unlock()
	if resp.StatusCode != 200 || up.hits.Load() != 1 || up.last.bodySum != sum(gz.Bytes()) {
		t.Fatalf("clean gzip body must be relayed as sent: %d hits=%d", resp.StatusCode, up.hits.Load())
	}
}

func TestPolicyBodyOverCapIsFlaggedAndForwardedWhole(t *testing.T) {
	up := newCountingUpstream(t, jsonReply)
	pol := &fakePolicy{}
	r := policyRig(t, up, pol, false)
	// A body just over the cap: the policy is told it is incomplete, and
	// an allowed request still goes upstream in full.
	pad := strings.Repeat("a", policyBodyCap)
	body := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"` + pad + `"}]}`)
	req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
	req.Header = clientHeaders(vendorToken)
	resp, err := r.client(false).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	calls := pol.seen()
	if len(calls) != 1 || !calls[0].Incomplete || len(calls[0].Body) != policyBodyCap {
		t.Fatalf("policy calls: %d incomplete=%v", len(calls), len(calls) == 1 && calls[0].Incomplete)
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	if resp.StatusCode != 200 || up.last.bodySum != sum(body) {
		t.Fatalf("over-cap body not relayed whole: %d", resp.StatusCode)
	}
}
