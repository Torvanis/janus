package httpapi

import (
	"context"
	"encoding/csv"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

type ownRequests struct {
	Requests []store.UsageEvent `json:"requests"`
	Runs     *store.ChargedRuns `json:"classifier_cost"`
}

// ownFigures is what a person sees of their spend: the list, the CSV and the
// dashboard.
func ownFigures(t *testing.T, h *harness, sess *auth.Session, filter string) (list ownRequests, rows [][]string, totals store.Totals) {
	t.Helper()
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/requests?range=day"+filter, nil), &list)
	raw := h.doAsSession(sess, http.MethodGet, "/api/v1/requests.csv?range=day"+filter, nil).Body.String()
	rows, err := csv.NewReader(strings.NewReader(raw)).ReadAll()
	if err != nil || len(rows) == 0 {
		t.Fatalf("CSV: %v\n%s", err, raw)
	}
	var d struct {
		Totals store.Totals `json:"totals"`
	}
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/dashboard/personal?range=day", nil), &d)
	return list, rows, d.Totals
}

func csvSum(t *testing.T, rows [][]string, columns ...string) (nano int64) {
	t.Helper()
	for i, name := range rows[0] {
		for _, want := range columns {
			if name != want {
				continue
			}
			for _, row := range rows[1:] {
				usd, err := strconv.ParseFloat(row[i], 64)
				if err != nil {
					t.Fatal(err)
				}
				nano += usage.NanoFromUSD(usd)
			}
		}
	}
	return nano
}

// With "Add to the request" the list, its CSV and the dashboard of a person
// add up to the same total: each request shows what its classifier runs cost.
// With the separate pool people see nothing of them.
func TestOwnRequestsShowTheClassifierCostTheyWereCharged(t *testing.T) {
	rig := classifierCostRig(t)
	h, ctx := rig.h, context.Background()
	sess := adminSession(t, h)
	chat := func() {
		t.Helper()
		seen := map[string]bool{}
		for _, e := range h.waitForUsageEventsNoWait() {
			seen[e.RequestID] = true
		}
		if rec := rig.chat(t, "Review this contract clause", nil); rec.Code != http.StatusOK {
			t.Fatal(rec.Body.String())
		}
		// The runs are rows of their own, so a number of rows says nothing
		// about this chat: wait for its row, then for its runs.
		own := ""
		for deadline := time.Now().Add(10 * time.Second); own == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			for _, e := range h.waitForUsageEventsNoWait() {
				if !seen[e.RequestID] {
					own = e.RequestID
				}
			}
		}
		if own == "" {
			t.Fatal("the chat is not in the request log")
		}
		runsOf(t, h, own)
		if err := h.server.Drain(ctx); err != nil {
			t.Fatal(err)
		}
	}

	chat()
	list, rows, totals := ownFigures(t, h, sess, "")
	if list.Runs != nil || list.Requests[0].ClassifierRuns != 0 || rows[0][len(rows[0])-1] != "charged_team" || totals.ClassifierRuns != 0 || totals.ClassifierCostNano != 0 {
		t.Errorf("separate pool: %+v, %v, %+v", list, rows[0], totals)
	}

	setClassifierCost(t, h, store.ClassifierCostRequest)
	chat()
	chat()
	// The check of what a tool brought into a chat has no request of its own.
	stray := &store.UsageEvent{ID: store.NewID(), CreatedAt: time.Now().UTC(), UserID: h.user.ID, ModelID: "m", ModelName: "chat-model", RunModelID: "guard-id", RunModelName: "secret-guard",
		ClientApp: store.InternalClientApp, EndpointPath: "/internal/secgw/classify", RequestID: "tool-output", HTTPStatus: 200, CostNano: 7_000_000}
	if err := h.store.InsertUsageEvent(ctx, stray); err != nil {
		t.Fatal(err)
	}

	for _, setting := range []string{store.ClassifierCostRequest, store.ClassifierCostSeparate} {
		// What was added to a request stays, also when the setting changes.
		setClassifierCost(t, h, setting)
		list, rows, totals = ownFigures(t, h, sess, "")
		if list.Runs == nil || len(list.Requests) != 3 {
			t.Fatalf("%s: %+v", setting, list)
		}
		var requests, classifiers, with int64
		for _, e := range list.Requests {
			requests, classifiers = requests+e.CostNano, classifiers+e.ClassifierCostNano
			if e.ClassifierRuns > 0 {
				with++
				if e.ClassifierCostNano < 3*runFee {
					t.Errorf("%s: %d runs of a request cost %d", setting, e.ClassifierRuns, e.ClassifierCostNano)
				}
			}
		}
		if with != 2 || list.Runs.UnlistedRuns != 1 || list.Runs.UnlistedCostNano != 7_000_000 || list.Runs.CostNano != classifiers+7_000_000 {
			t.Errorf("%s: %d requests with runs, in all %+v", setting, with, *list.Runs)
		}
		if want := requests + classifiers + list.Runs.UnlistedCostNano; totals.CostNano != want || totals.ClassifierRuns != list.Runs.Runs || totals.ClassifierCostNano != list.Runs.CostNano {
			t.Errorf("%s: the list adds up to %d, the dashboard says %+v", setting, want, totals)
		}
		if got := csvSum(t, rows, "cost_usd", "classifier_cost_usd"); got != totals.CostNano {
			t.Errorf("%s: the CSV adds up to %d, the dashboard says %d", setting, got, totals.CostNano)
		}
	}

	// A list that is narrowed down has its own runs, and no row for others.
	list, rows, _ = ownFigures(t, h, sess, "&status=success")
	if list.Runs == nil || list.Runs.UnlistedRuns != 0 || len(rows) != 4 {
		t.Errorf("narrowed: %+v, %d rows", list.Runs, len(rows))
	}

	// Names and verdicts of classifiers stay with administrators.
	for _, path := range []string{"/api/v1/requests?range=day", "/api/v1/requests.csv?range=day", "/api/v1/dashboard/personal?range=day"} {
		body := h.doAsSession(sess, http.MethodGet, path, nil).Body.String()
		for _, never := range []string{"secret-guard", "guard-id", rig.classifier.ID, rig.classifier.Name, store.InternalClientApp} {
			if strings.Contains(body, never) {
				t.Errorf("%s shows %q", path, never)
			}
		}
	}
	// Somebody else sees none of it.
	other, rows, totals := ownFigures(t, h, h.sessionFor(t, "somebody@example.com"), "")
	if other.Runs != nil || len(rows) != 1 || totals.CostNano != 0 {
		t.Errorf("another person: %+v %v %+v", other, rows, totals)
	}
}
