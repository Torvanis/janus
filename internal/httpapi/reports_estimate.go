package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// reportEstimateTTL is how long one user's estimate of one definition is
// reused: the builder's live preview asks on every edit, and repeated asks
// for the same definition (or a burst of them) cost one estimate.
const reportEstimateTTL = 30 * time.Second

// reportEstimateCacheMax bounds the cache; it is cleared when full.
const reportEstimateCacheMax = 2000

type reportEstimateEntry struct {
	at   time.Time
	body map[string]any
}

var reportEstimateCache = struct {
	sync.Mutex
	m map[string]reportEstimateEntry
}{m: map[string]reportEstimateEntry{}}

// reportEstimate serves GET/POST /reports/estimate: the pre-flight estimate
// of a definition for the requester, without queueing a run. Same
// authorization and scope rules as POST /reports/runs (active user, valid
// definition, live scope check). GET takes the definition as JSON in the
// definition query parameter; POST as {"definition": {...}}.
//
// The response always has status 200 for a valid, authorized definition:
// {"estimate": {...}, "admitted": bool} plus, when a run would be refused,
// "cause", "suggested_fix" and "message" exactly as the 422 of POST
// /reports/runs would carry them.
func (s *Server) reportEstimate(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	var d reporting.Definition
	if r.Method == http.MethodGet {
		raw := r.URL.Query().Get("definition")
		if raw == "" || json.Unmarshal([]byte(raw), &d) != nil {
			reportHTTPError(w, 400, "Invalid report definition")
			return
		}
	} else {
		var b struct {
			Definition reporting.Definition `json:"definition"`
		}
		if !reportDecode(w, r, &b) {
			return
		}
		d = b.Definition
	}
	if !s.reportValid(w, r, u, d) {
		return
	}
	canon, _ := json.Marshal(d)
	sum := sha256.Sum256(append([]byte(u.ID+"\x00"), canon...))
	key := hex.EncodeToString(sum[:])
	now := time.Now().UTC()
	reportEstimateCache.Lock()
	if e, ok := reportEstimateCache.m[key]; ok && now.Sub(e.at) < reportEstimateTTL {
		reportEstimateCache.Unlock()
		WriteJSON(w, 200, e.body)
		return
	}
	reportEstimateCache.Unlock()
	est, err := s.Store.PreflightReportRun(r.Context(), u.ID, d, now)
	body := map[string]any{"estimate": est, "admitted": true}
	var tooLarge *store.ReportTooLargeError
	switch {
	case errors.As(err, &tooLarge):
		body["estimate"] = tooLarge.Estimate
		body["admitted"] = false
		body["cause"] = store.ReportCauseTooLarge
		body["suggested_fix"] = tooLarge.Failure.Fix
		body["message"] = tooLarge.Failure.Message
	case err != nil:
		reportStoreError(w, err)
		return
	}
	reportEstimateCache.Lock()
	if len(reportEstimateCache.m) >= reportEstimateCacheMax {
		reportEstimateCache.m = map[string]reportEstimateEntry{}
	}
	reportEstimateCache.m[key] = reportEstimateEntry{at: now, body: body}
	reportEstimateCache.Unlock()
	WriteJSON(w, 200, body)
}
