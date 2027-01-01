package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// While an administrator records prompts or answers, the people whose requests
// can be among them are told, and nobody else.
func TestPeopleAreToldWhileContentIsRecorded(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	retention := store.TroubleshootingRetention{MaxAgeHours: 24}
	who := func(ids ...string) *store.TroubleshootingCriteria {
		return &store.TroubleshootingCriteria{UserIDs: ids}
	}
	me := h.user.ID
	for name, c := range map[string]struct {
		filter            store.TroubleshootingFilter
		request, response bool
		until             time.Duration
		told              bool
	}{
		"everything":               {store.TroubleshootingFilter{}, true, true, time.Hour, true},
		"answers only":             {store.TroubleshootingFilter{}, false, true, time.Hour, true},
		"no end":                   {store.TroubleshootingFilter{}, true, false, 0, true},
		"headers only":             {store.TroubleshootingFilter{}, false, false, time.Hour, false},
		"over":                     {store.TroubleshootingFilter{}, true, true, -time.Hour, false},
		"me":                       {store.TroubleshootingFilter{UserIDs: []string{me}}, true, true, time.Hour, true},
		"somebody else":            {store.TroubleshootingFilter{UserIDs: []string{"other"}}, true, true, time.Hour, false},
		"other or a model":         {store.TroubleshootingFilter{Match: "any", UserIDs: []string{"other"}, Models: []string{"m"}}, true, true, time.Hour, true},
		"other, any":               {store.TroubleshootingFilter{Match: "any", UserIDs: []string{"other"}}, true, true, time.Hour, false},
		"a model":                  {store.TroubleshootingFilter{Models: []string{"m"}}, true, true, time.Hour, true},
		"other required":           {store.TroubleshootingFilter{Require: who("other")}, true, true, time.Hour, false},
		"everybody but me":         {store.TroubleshootingFilter{Exclude: who(me)}, true, true, time.Hour, false},
		"everybody but the others": {store.TroubleshootingFilter{Exclude: who("other")}, true, true, time.Hour, true},
	} {
		cfg := store.TroubleshootingConfig{Filter: c.filter, Retention: retention, CaptureRequestBody: c.request, CaptureResponseBody: c.response}
		if err := cfg.Validate(false); err != nil {
			t.Fatal(name, err)
		}
		var until time.Time
		if c.until != 0 {
			until = time.Now().UTC().Add(c.until)
		}
		if _, err := h.store.CreateTroubleshootingSession(ctx, cfg, until, "admin"); err != nil {
			t.Fatal(name, err)
		}
		h.server.InvalidateConfigCache()
		got, told := decodeBody(t, h.do(http.MethodGet, "/api/v1/me", nil))["content_capture"].(map[string]any)
		if told != c.told || told && (got["until"] != nil) != (c.until != 0) {
			t.Errorf("%s: told %v (%v), want %v", name, told, got, c.told)
		}
	}
}
