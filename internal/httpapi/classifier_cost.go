package httpapi

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/classify"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Who pays for classifier runs (store/classifier_cost.go).
//
// With the setting on "request", handleProxy and handleDecision put a runBill
// on the request's context. The runs of the request find it there. A run can
// end before the request knows its model (Auto-routing decides it) and also
// long after the reply (shadow routing, Usage insights in the background), so
// a run waits on the bill until the request is over and is written at once
// after that. The setting is read once, when the request starts.

type ctxRunBill struct{}

// runBill holds the runs of one request until its caller and model are known.
type runBill struct {
	mu      sync.Mutex
	owner   *runOwner
	waiting []func(*runOwner)
}

// runOwner is what a run takes over from its request.
type runOwner struct {
	event   store.UsageEvent
	subject quota.Subject
}

func (s *Server) classifierCostMode(ctx context.Context) string {
	mode, err := cachedRead(&s.configCache, "classifier_cost", func() (string, error) { return s.Store.ClassifierCostMode(ctx) })
	if err != nil {
		s.Logger.WarnContext(ctx, "read the classifier cost setting; the runs of this request are counted separately", "error", err.Error())
		return store.ClassifierCostSeparate
	}
	return mode
}

// openRunBill returns the request with a bill on its context, and the function
// that closes it when the request is over. Both do nothing while runs are
// counted separately.
func (s *Server) openRunBill(r *http.Request, event *store.UsageEvent) (*http.Request, func()) {
	if s.classifierCostMode(r.Context()) != store.ClassifierCostRequest {
		return r, func() {}
	}
	b := &runBill{}
	return r.WithContext(context.WithValue(r.Context(), ctxRunBill{}, b)), func() { b.close(newRunOwner(event)) }
}

func runBillFrom(ctx context.Context) *runBill {
	b, _ := ctx.Value(ctxRunBill{}).(*runBill)
	return b
}

// withRunBill carries the bill of from into a context that does not descend
// from the request's.
func withRunBill(ctx, from context.Context) context.Context {
	if b := runBillFrom(from); b != nil {
		return context.WithValue(ctx, ctxRunBill{}, b)
	}
	return ctx
}

// newRunOwner copies what a run needs from the request's event. The event may
// be in the hands of its writer by now, which only sets its ID and counters.
func newRunOwner(e *store.UsageEvent) *runOwner {
	o := &runOwner{event: store.UsageEvent{
		UserID: e.UserID, ServiceTokenID: e.ServiceTokenID, TokenID: e.TokenID, TeamIDs: e.TeamIDs, GroupIDs: e.GroupIDs,
		ModelID: e.ModelID, ModelName: e.ModelName, RequestedModelName: e.RequestedModelName, SubscriptionID: e.SubscriptionID,
		ManagedModelID: e.ManagedModelID, ServedManagedModelID: e.ServedManagedModelID,
		ModelFamily: e.ModelFamily, Project: e.Project, CostCenter: e.CostCenter,
	}, subject: quota.UserSubject(e.UserID, splitNonEmpty(e.TeamIDs))}
	if e.ServiceTokenID != "" {
		o.subject = quota.ServiceTokenSubject(e.ServiceTokenID)
	}
	return o
}

// jobRunBill is the bill for the check of a finished video: the caller who
// started the job and the model that made the video.
func (s *Server) jobRunBill(ctx context.Context, d *jobDetail, job *store.MediaJob, model *store.Model) context.Context {
	if !d.RunsOnRequest {
		return ctx
	}
	e := &store.UsageEvent{UserID: d.UserID, TokenID: d.TokenID, ServiceTokenID: d.ServiceTokenID, TeamIDs: d.TeamIDs,
		GroupIDs: d.GroupIDs, RequestedModelName: job.RequestedModel}
	s.stampServedModel(ctx, e, model)
	if job.AccessID != "" && job.AccessID != job.ModelID {
		e.ManagedModelID = job.AccessID
	}
	return context.WithValue(ctx, ctxRunBill{}, &runBill{owner: newRunOwner(e)})
}

// withCallerRuns is the bill for checks made for a person or service token
// outside a request to /v1: what a chat's tools brought in, a call the
// inspecting proxy holds, a coding tool's hook. The token and the team are
// those of the token on the context or, without one, of tokenID.
func (s *Server) withCallerRuns(ctx context.Context, e store.UsageEvent, user *store.User) context.Context {
	if s.classifierCostMode(ctx) != store.ClassifierCostRequest {
		return ctx
	}
	if e.ServiceTokenID == "" && user != nil {
		tctx := ctx
		if t := TokenFrom(ctx); t != nil {
			e.TokenID = t.ID
		} else if e.TokenID != "" {
			t, err := s.Store.TokenByID(ctx, e.TokenID)
			if err == nil {
				tctx = context.WithValue(ctx, ctxToken, t)
			}
		}
		groups, teams, err := s.principalContext(tctx, user)
		if err != nil {
			s.Logger.WarnContext(ctx, "the team of a classifier run is unknown", "error", err.Error(), "user_id", user.ID)
		}
		e.GroupIDs, e.TeamIDs = groups, strings.Join(teams, ",")
	}
	return context.WithValue(ctx, ctxRunBill{}, &runBill{owner: newRunOwner(&e)})
}

// close names who pays: for the runs that wait, and for those to come. A voice
// call does it as soon as its model answers, because it can go on for hours,
// and once more at the end.
func (b *runBill) close(o *runOwner) {
	b.mu.Lock()
	b.owner = o
	waiting := b.waiting
	b.waiting = nil
	b.mu.Unlock()
	for _, write := range waiting {
		write(o)
	}
}

// writeRun records one classifier run: on nobody, or on the request that
// caused it.
func (s *Server) writeRun(ctx context.Context, run *store.UsageEvent, logMsg string) {
	b := runBillFrom(ctx)
	if b == nil {
		s.writeUsage(ctx, run, logMsg, nil)
		return
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = time.Now().UTC()
	}
	b.mu.Lock()
	if b.owner == nil {
		s.pending.Add(1) // a shutdown waits for it
		b.waiting = append(b.waiting, func(owner *runOwner) {
			defer s.pending.Done()
			s.chargeRun(ctx, run, owner, logMsg)
		})
		b.mu.Unlock()
		return
	}
	owner := b.owner
	b.mu.Unlock()
	s.chargeRun(ctx, run, owner, logMsg)
}

// chargeRun writes a run under the caller and the model of its request, and
// counts its cost against their spending limits. The provider stays the
// classifier's: that is who gets the money.
func (s *Server) chargeRun(ctx context.Context, run *store.UsageEvent, o *runOwner, logMsg string) {
	p := &o.event
	run.RunModelID, run.RunModelName = run.ModelID, run.ModelName
	if run.RunModelID == "" {
		run.RunModelID = run.ModelName
	}
	run.UserID, run.ServiceTokenID, run.TokenID, run.TeamIDs, run.GroupIDs = p.UserID, p.ServiceTokenID, p.TokenID, p.TeamIDs, p.GroupIDs
	run.Project, run.CostCenter = p.Project, p.CostCenter
	if p.ModelID != "" || p.SubscriptionID != "" {
		// Refused before a model was found: the cost stays on the
		// classifier's name, under the caller.
		run.ModelID, run.ModelName, run.ModelFamily = p.ModelID, p.ModelName, p.ModelFamily
	}
	run.RequestedModelName, run.ManagedModelID, run.ServedManagedModelID = p.RequestedModelName, p.ManagedModelID, p.ServedManagedModelID
	if s.Quota == nil || run.CostNano == 0 || (o.subject.UserID == "" && o.subject.ServiceTokenID == "") {
		s.writeUsage(ctx, run, logMsg, nil)
		return
	}
	cost := quota.Delta{CostNano: run.CostNano}
	s.writeUsageWith(ctx, run, logMsg, func(bg context.Context) {
		var err error
		if run.Ledger, err = s.Quota.LedgerAdds(bg, o.subject, run.ModelID, cost, run.CreatedAt, run.ManagedModelID, run.ServedManagedModelID); err != nil {
			s.Logger.WarnContext(bg, "read quota rules for a classifier run", "error", err.Error(), "request_id", run.RequestID)
		}
	}, func(bg context.Context) {
		if err := s.Quota.Recorded(bg, o.subject, run.ModelID, cost, run.Ledger, run.ManagedModelID, run.ServedManagedModelID); err != nil {
			s.Logger.ErrorContext(bg, "record the cost of a classifier run", "error", err.Error(), "request_id", run.RequestID)
		}
	})
}

// meterInsightsCall records the calls Usage insights made to label a request.
// A question that rode along on a security check made none.
func (s *Server) meterInsightsCall(ctx context.Context, requestID string, plan *classify.Plan, o classify.Outcome) {
	if o.Calls == 0 || o.Status == store.ClassificationStatusDropped {
		return
	}
	run := &store.UsageEvent{
		ModelID: plan.ModelID, ModelName: plan.ModelName, UpstreamID: plan.UpstreamID,
		HTTPMethod: http.MethodPost, Modality: "classification", EndpointPath: "/internal/insights/classify",
		ClientApp: store.InternalInsightsClientApp, RequestBytes: int64(o.InputChars),
		LatencyMs: int(o.Timing.Elapsed.Milliseconds()), UpstreamMs: int(o.Timing.Elapsed.Milliseconds()),
		RequestID: requestID, HTTPStatus: http.StatusOK, AccountingMode: usage.AccountingNone,
		TokensIn: o.Usage.TokensIn, TokensOut: o.Usage.TokensOut, TokensCached: o.Usage.TokensCached,
	}
	if o.Status != store.ClassificationStatusOK {
		run.HTTPStatus, run.ErrorCode = http.StatusBadGateway, CodeUpstreamDown
	}
	if s.Config == nil || !s.Config.LocalOnly {
		run.CostNano = o.CostNano
	}
	switch {
	case s.Config != nil && s.Config.LocalOnly:
		run.CostStatus = "disabled"
	case o.CostNano > 0:
		run.CostStatus = "priced"
	case o.Usage.CostReported:
		run.CostStatus = "known_free"
	default:
		run.CostStatus = "unpriced"
	}
	if o.Usage.TokensIn > 0 || o.Usage.TokensOut > 0 || o.Usage.CostReported {
		run.AccountingMode = usage.AccountingUpstream
	}
	s.writeRun(ctx, run, "insights: write classifier usage event")
}

// handleGetClassifierCost returns the setting.
func (s *Server) handleGetClassifierCost(w http.ResponseWriter, r *http.Request) {
	mode, err := s.Store.ClassifierCostMode(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"mode": mode})
}

// handlePutClassifierCost changes the setting for new requests.
func (s *Server) handlePutClassifierCost(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode string `json:"mode"`
	}
	if err := decodeJSON(r, &in); err != nil {
		WriteError(w, r, err)
		return
	}
	if in.Mode != store.ClassifierCostSeparate && in.Mode != store.ClassifierCostRequest {
		WriteError(w, r, ErrInvalidRequest("Send mode as separate or request.").WithParam("mode"))
		return
	}
	before, err := s.Store.ClassifierCostMode(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := s.Store.SetClassifierCostMode(r.Context(), in.Mode); err != nil {
		WriteError(w, r, err)
		return
	}
	s.InvalidateConfigCache()
	s.audit(r, "classifier_cost_updated", "system_setting", store.SettingClassifierCost, map[string]any{"mode": before}, map[string]any{"mode": in.Mode})
	WriteJSON(w, http.StatusOK, map[string]any{"mode": in.Mode})
}
