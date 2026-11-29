package inspectproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

const accessMsg = "AI subscription tools are turned off for your account. Use Janus Chat at https://janus.example/chat."

// fakeAccess refuses the users in deny and otherwise defers to fakePolicy.
type fakeAccess struct {
	fakePolicy
	amu   sync.Mutex
	deny  map[string]string // user id -> reason
	aerr  error
	asked []AccessRequest
}

func (f *fakeAccess) Access(_ context.Context, req AccessRequest) (PolicyDecision, error) {
	f.amu.Lock()
	f.asked = append(f.asked, req)
	f.amu.Unlock()
	if f.aerr != nil {
		return PolicyDecision{}, f.aerr
	}
	if reason, ok := f.deny[req.Principal.UserID]; ok {
		return PolicyDecision{Block: true, Reason: reason, Message: accessMsg}, nil
	}
	return PolicyDecision{}, nil
}

func (f *fakeAccess) accessCalls() int {
	f.amu.Lock()
	defer f.amu.Unlock()
	return len(f.asked)
}

// TestAccessBlocksEveryDecryptedRequest: a refused caller gets nothing
// through on any path of a decrypted host (model calls, model lists,
// token counts, telemetry), in each vendor's error shape, and the
// upstream is never dialled.
func TestAccessBlocksEveryDecryptedRequest(t *testing.T) {
	cases := []struct {
		name, host, method, path string
		body                     []byte
		status                   int
		recognized               bool
		provider                 string
	}{
		{"anthropic messages", "api.anthropic.com", http.MethodPost, "/v1/messages", []byte(fmt.Sprintf(claudeCodeBody, true)), 451, true, "anthropic"},
		{"anthropic models", "api.anthropic.com", http.MethodGet, "/v1/models", nil, 451, false, "anthropic"},
		{"anthropic telemetry", "api.anthropic.com", http.MethodPost, "/api/event_logging/batch", []byte(`{"events":[]}`), 451, false, "anthropic"},
		{"codex", "chatgpt.com", http.MethodPost, "/backend-api/codex/responses", []byte(`{"model":"gpt-5.5-codex","input":"hi"}`), 400, true, "openai"},
		{"codex models", "chatgpt.com", http.MethodGet, "/backend-api/codex/models", nil, 400, false, "openai"},
		{"gemini", "generativelanguage.googleapis.com", http.MethodPost, "/v1beta/models/gemini-3-pro:generateContent", []byte(`{"contents":[]}`), 403, true, "google"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up := newCountingUpstream(t, jsonReply)
			pol := &fakeAccess{deny: map[string]string{"user-1": "subscription_tools_blocked"}}
			r := policyRig(t, up, pol, false, c.host)
			var body io.Reader
			if c.body != nil {
				body = bytes.NewReader(c.body)
			}
			req, _ := http.NewRequest(c.method, "https://"+c.host+c.path, body)
			req.Header = clientHeaders(vendorToken)
			resp, err := r.client(true).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != c.status || resp.Header.Get("X-Janus-Security-Action") != "blocked" {
				t.Fatalf("status %d (want %d) %s", resp.StatusCode, c.status, got)
			}
			if !strings.Contains(string(got), "Blocked by Janus: "+accessMsg) {
				t.Fatalf("body lacks the redirect message: %s", got)
			}
			if up.hits.Load() != 0 {
				t.Fatal("a refused caller reached the upstream")
			}
			if n := len(pol.seen()); n != 0 {
				t.Fatalf("the content check ran %d times for a refused caller", n)
			}
			ev := r.rec.next(t)
			if ev.Decision != store.InspectDecisionBlock || ev.PolicyReason != "subscription_tools_blocked" || ev.HTTPStatus != c.status ||
				ev.Provider != c.provider {
				t.Fatalf("event = %+v", ev)
			}
			if c.recognized && ev.RequestedModel == "" {
				t.Fatalf("a refused model call should still name the model: %+v", ev)
			}
			assertNoSecrets(t, "block body", string(got))
		})
	}
}

// TestAccessAllowedCallerUnchanged: a caller the access check allows goes
// through the content check and upstream as before; side calls too.
func TestAccessAllowedCallerUnchanged(t *testing.T) {
	up := newCountingUpstream(t, jsonReply)
	pol := &fakeAccess{deny: map[string]string{"someone-else": "child_safety"}}
	r := policyRig(t, up, pol, false)
	body := []byte(fmt.Sprintf(claudeCodeBody, false))
	req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
	req.Header = clientHeaders(vendorToken)
	resp, err := r.client(false).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || sum(got) != sum([]byte(messagesJSON)) || up.hits.Load() != 1 {
		t.Fatalf("allowed caller: %d hits=%d", resp.StatusCode, up.hits.Load())
	}
	if ev := r.rec.next(t); ev.Decision != store.InspectDecisionAllow {
		t.Fatalf("event = %+v", ev)
	}
	req, _ = http.NewRequest(http.MethodGet, "https://api.anthropic.com/v1/models", nil)
	req.Header = clientHeaders(vendorToken)
	resp, err = r.client(false).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || up.hits.Load() != 2 || pol.accessCalls() != 2 || len(pol.seen()) != 1 {
		t.Fatalf("side call: %d hits=%d access=%d checks=%d", resp.StatusCode, up.hits.Load(), pol.accessCalls(), len(pol.seen()))
	}
}

// TestAccessFailMode: an access check that errors follows the fail mode.
func TestAccessFailMode(t *testing.T) {
	for _, open := range []bool{false, true} {
		t.Run(fmt.Sprintf("open=%t", open), func(t *testing.T) {
			up := newCountingUpstream(t, jsonReply)
			pol := &fakeAccess{aerr: errors.New("database is down")}
			r := policyRig(t, up, pol, open)
			r.proxy.policyTimeout = 200 * time.Millisecond
			req, _ := http.NewRequest(http.MethodGet, "https://api.anthropic.com/v1/models", nil)
			req.Header = clientHeaders(vendorToken)
			resp, err := r.client(false).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if open {
				if resp.StatusCode != 200 || up.hits.Load() != 1 {
					t.Fatalf("fail open: %d hits=%d", resp.StatusCode, up.hits.Load())
				}
				return
			}
			if resp.StatusCode != 451 || up.hits.Load() != 0 || strings.Contains(string(got), "database") {
				t.Fatalf("fail closed: %d hits=%d %s", resp.StatusCode, up.hits.Load(), got)
			}
			if ev := r.rec.next(t); ev.PolicyReason != reasonUnavailable || ev.Decision != store.InspectDecisionBlock {
				t.Fatalf("event = %+v", ev)
			}
		})
	}
}
