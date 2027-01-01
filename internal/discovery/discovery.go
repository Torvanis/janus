// Package discovery polls configured upstreams for the models they expose and
// records them for admin curation.
package discovery

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/alerting"
	"github.com/torvanis/janus/internal/capability"
	"github.com/torvanis/janus/internal/crypto"
	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/pricecatalog"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
)

// Result summarizes one discovery run.
type Result struct {
	UpstreamID string `json:"upstream_id"`
	Upstream   string `json:"upstream"`
	Found      int    `json:"models_found"`
	New        int    `json:"models_new"`
	Stale      int    `json:"models_stale"`
	Error      string `json:"error,omitempty"`
	DurationMs int64  `json:"duration_ms"`
}

// Service runs discovery on a schedule and on demand.
//
// The schedule has two layers: interval is the process-wide default from
// JANUS_DISCOVERY_INTERVAL_MINUTES, and an administrator may override it at
// runtime through the system_setting table (store.SettingDiscoveryInterval).
// The loop re-reads the effective interval before every wait, so a change
// takes effect without a restart, and Reschedule wakes the loop so a shorter
// interval applies immediately rather than after the current (longer) wait.
type Service struct {
	store    *store.Store
	cipher   *crypto.Cipher
	client   *http.Client
	metrics  *telemetry.Metrics
	alerts   *alerting.Dispatcher
	logger   *slog.Logger
	interval time.Duration
	// replica tells this process apart from the others that check the same
	// upstreams: they share one count of failed checks in a row.
	replica string
	// failures is what this process saw itself (upstreamID -> streak).
	failures  sync.Map
	answered  sync.Map // upstreamID -> true once it answered this process
	lastRunAt time.Time
	// retryAt, when later than the next scheduled run, holds the
	// scheduler off after a run that could not list the upstreams (the
	// database was unreachable): see failedRunBackoff.
	retryAt time.Time
	// failedRunBackoff overrides the wait after such a failed run (tests).
	failedRunBackoff time.Duration
	mu               sync.RWMutex
	wake             chan struct{}
	// clientFor, when set, returns the client for one upstream's discovery
	// (the shared client with that upstream's header policy).
	clientFor func(up *store.Upstream) *http.Client
	// catalog is the price catalog in use; nil means the bundled one.
	catalog func() *pricecatalog.Loaded
}

// SetPriceCatalog makes discovery price new and existing models from the
// catalog f returns (the refreshed one, when the refresh is on).
func (s *Service) SetPriceCatalog(f func() *pricecatalog.Loaded) { s.catalog = f }

func (s *Service) priceCatalog() *pricecatalog.Loaded {
	if s.catalog != nil {
		return s.catalog()
	}
	l, _ := pricecatalog.Bundled()
	return l
}

// SetClientFor makes discovery call each upstream through the client f
// returns for it. Set once, before the service runs.
func (s *Service) SetClientFor(f func(up *store.Upstream) *http.Client) { s.clientFor = f }

// Client is the shared client discovery was built with.
func (s *Service) Client() *http.Client { return s.client }

// New builds a discovery service.
func New(s *store.Store, cipher *crypto.Cipher, client *http.Client, metrics *telemetry.Metrics, alerts *alerting.Dispatcher, logger *slog.Logger, interval time.Duration) *Service {
	return &Service{store: s, cipher: cipher, client: client, metrics: metrics, alerts: alerts, logger: logger, interval: interval, replica: store.NewID(), wake: make(chan struct{}, 1)}
}

// LastRun reports when discovery last completed.
func (s *Service) LastRun() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastRunAt
}

// retryTime is the earliest time the scheduler may run again after a failed
// run (zero when the last run did not fail).
func (s *Service) retryTime() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.retryAt
}

// DefaultInterval is the environment-configured polling interval, before any
// runtime override.
func (s *Service) DefaultInterval() time.Duration { return s.interval }

// EffectiveInterval is the interval the scheduler will actually honor: the
// stored runtime override when one is set, otherwise the environment default.
// A store read failure falls back to the default so a database blip can never
// stall discovery; it is logged because the operator's setting is being
// ignored while it lasts.
func (s *Service) EffectiveInterval(ctx context.Context) time.Duration {
	if s.store == nil {
		return s.interval
	}
	o, err := s.store.DiscoveryIntervalOverride(ctx)
	if err != nil {
		s.logger.WarnContext(ctx, "read discovery interval override; using environment default", "error", err.Error())
		return s.interval
	}
	if o.Minutes > 0 {
		return time.Duration(o.Minutes) * time.Minute
	}
	return s.interval
}

// Reschedule wakes the scheduling loop so it re-reads the effective interval
// now. Call it after changing the override; without it a change from 60 to 2
// minutes would only take effect after the in-flight 60-minute wait. It never
// blocks: a wake already pending is enough.
func (s *Service) Reschedule() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// DefaultFailedRunBackoff is how long the scheduler waits before trying
// again after a run that could not even list the upstreams. Such a run ends
// without updating LastRun (nothing was discovered), so without a wait of its
// own the loop, which schedules from LastRun, would retry at once. While
// database connection attempts fail fast (the connect pause after a
// timeout), that was a hot loop: one replica logged over 400,000 lines in
// four seconds during a PostgreSQL failover.
const DefaultFailedRunBackoff = 30 * time.Second

func (s *Service) failedBackoff() time.Duration {
	if s.failedRunBackoff > 0 {
		return s.failedRunBackoff
	}
	return DefaultFailedRunBackoff
}

// Run polls every enabled upstream once.
func (s *Service) Run(ctx context.Context) []Result {
	upstreams, err := s.store.ListUpstreams(ctx)
	if err != nil {
		backoff := s.failedBackoff()
		s.logger.ErrorContext(ctx, "list upstreams for discovery", "error", err.Error(), "retry_in_seconds", backoff.Seconds())
		s.mu.Lock()
		s.retryAt = time.Now().UTC().Add(backoff)
		s.mu.Unlock()
		return nil
	}
	results := []Result{}
	for _, up := range upstreams {
		if !up.Enabled {
			continue
		}
		results = append(results, s.RunFor(ctx, up))
	}
	s.mu.Lock()
	s.lastRunAt = time.Now().UTC()
	s.mu.Unlock()
	return results
}

// RunFor polls a single upstream and records the outcome.
func (s *Service) RunFor(ctx context.Context, up *store.Upstream) Result {
	started := time.Now()
	res := Result{UpstreamID: up.ID, Upstream: up.Name}

	a, err := adapter.Get(up.AdapterType)
	if err != nil {
		return s.fail(ctx, up, res, err, started)
	}
	apiKey, err := s.cipher.Decrypt(up.EncryptedKey())
	if err != nil {
		return s.fail(ctx, up, res, err, started)
	}
	discoverCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// A provider that lists some models in a separate best-effort request
	// reports here when that request failed; those rows are kept as they
	// are instead of being marked stale.
	report := &adapter.DiscoveryReport{}
	discoverCtx = adapter.WithDiscoveryReport(discoverCtx, report)
	client := s.client
	if s.clientFor != nil {
		client = s.clientFor(up)
	}
	// ComfyUI: the models are the administrator's workflow templates.
	configuredModels := false
	if l, ok := a.(adapter.ConfiguredModelLister); ok && l.UsesConfiguredModels() {
		configuredModels = true
		configured, err := s.configuredModels(ctx, up)
		if err != nil {
			return s.fail(ctx, up, res, err, started)
		}
		discoverCtx = adapter.WithConfiguredModels(discoverCtx, configured)
	}
	models, err := a.Discover(discoverCtx, adapter.Upstream{
		ID: up.ID, Name: up.Name, BaseURL: up.BaseURL, APIKey: apiKey, AdapterType: up.AdapterType,
	}, client)
	if err != nil {
		return s.fail(ctx, up, res, err, started)
	}
	// An upstream that is restarting (vLLM, llama.cpp) can answer an empty
	// list. Taken at face value that would mark every enabled model stale,
	// so an empty listing from an upstream with enabled models counts as a
	// failed run and leaves the rows as they are.
	// Administrator-made models (ComfyUI templates) are listed from the
	// database, so an empty list is the truth: the last one was deleted.
	if len(models) == 0 && !configuredModels {
		enabled, err := s.store.ListModels(ctx, store.ModelFilter{UpstreamID: up.ID, Status: store.ModelEnabled})
		if err != nil {
			return s.fail(ctx, up, res, err, started)
		}
		if len(enabled) > 0 {
			return s.fail(ctx, up, res, fmt.Errorf("the upstream listed no models although %d of its models are enabled; keeping them as they are", len(enabled)), started)
		}
	}

	seen := make([]string, 0, len(models))
	catalog := s.priceCatalog()
	// Most polls repeat what is stored: only models with news are written.
	known, err := s.store.KnownModels(ctx, up.ID)
	if err != nil {
		return s.fail(ctx, up, res, err, started)
	}
	var unchanged []string
	for _, m := range models {
		// The catalog is the reference layer: exact model first, else the
		// default for the provider and model type. The provider's API
		// prices (values) and administrator overrides rank above it.
		reference, referenceSources := pricecatalog.Reference(catalog, up.AdapterType, up.BaseURL, m.Name, m.Modalities)
		values := m.Rates
		if values == nil {
			values = map[string]int64{}
		}
		if m.ContextWindow > 0 {
			values["context_window"] = m.ContextWindow
		}
		automatic := store.AutomaticMetadata{Upstream: values, Reference: reference, ReferenceSources: referenceSources, Warnings: m.MetadataWarnings}
		facts := capability.FromProvider(m.Capabilities, started.UTC())
		if known[m.Name].Unchanged(m.Modalities, automatic, facts) {
			unchanged = append(unchanged, m.Name)
			seen = append(seen, m.Name)
			continue
		}
		delete(known, m.Name) // a second row of the same name compares with nothing
		created, err := s.store.UpsertDiscoveredMetadata(ctx, up.ID, m.Name, m.Modalities, automatic)
		if err != nil {
			return s.fail(ctx, up, res, err, started)
		}
		if created {
			res.New++
		}
		// What the provider's list says the model can do. Losing it costs
		// detail on the model card, not the discovery run.
		if err := s.store.SetDiscoveredCapabilities(ctx, up.ID, m.Name, facts); err != nil {
			s.logger.WarnContext(ctx, "record discovered capabilities", "model", m.Name, "error", err.Error())
		}
		// A provider that can identify a guard classifier at discovery time
		// (TEI's /info names the label set) hands the role over, but only on
		// a model that has never been given one. An admin's explicit
		// assignment — or explicit clearing — is never undone by a poll:
		// only a NEWLY created model can be blank here, so a cleared role on
		// an existing model is left alone.
		if m.ClassifierRole != "" && created {
			if existing, err := s.store.ModelByUpstreamAndName(ctx, up.ID, m.Name); err == nil && existing.ClassifierRole == "" {
				if err := s.store.SetModelClassifierRole(ctx, existing.ID, m.ClassifierRole); err != nil {
					s.logger.WarnContext(ctx, "apply discovered classifier role", "model", m.Name, "error", err.Error())
				}
			}
		}
		seen = append(seen, m.Name)
	}
	if err := s.store.TouchDiscoveredModels(ctx, up.ID, unchanged); err != nil {
		return s.fail(ctx, up, res, err, started)
	}
	var keepRoles []string
	for role, why := range report.Unlisted() {
		keepRoles = append(keepRoles, role)
		s.logger.WarnContext(ctx, "model discovery could not list some models; keeping them as they are", "upstream", up.Name, "classifier_role", role, "error", why)
	}
	stale, staleEnabled, err := s.store.MarkStaleModelsReport(ctx, up.ID, seen, keepRoles)
	if err != nil {
		return s.fail(ctx, up, res, err, started)
	}
	res.Found = len(models)
	res.Stale = stale
	res.DurationMs = time.Since(started).Milliseconds()

	last, failing := s.failures.LoadAndDelete(up.ID)
	wasCutOff := failing && last.(streak).wasCutOff
	if failed, err := s.store.ClearFailedChecks(ctx, store.UpstreamCheck(up.ID)); err != nil {
		s.logger.WarnContext(ctx, "clear failed upstream checks", "error", err.Error())
	} else if failed {
		failing = true
	}
	_, before := s.answered.Load(up.ID)
	if wasCutOff || !before {
		// Only the replica that was cut off ends that alert: the others
		// reached the upstream all along.
		if _, err := s.store.ReleaseAlert(ctx, upstreamCutOffKey(up.ID)); err != nil {
			s.logger.WarnContext(ctx, "release upstream alert", "error", err.Error())
		}
	}
	if failing || !before {
		// The upstream answers again: free its "unreachable" claim so the
		// next outage is announced. The first answer after a start counts
		// too: the claim may date from an outage before the restart.
		if _, err := s.store.ReleaseAlert(ctx, upstreamDownKey(up.ID)); err != nil {
			s.logger.WarnContext(ctx, "release upstream alert", "error", err.Error())
		} else {
			s.answered.Store(up.ID, true)
		}
	}
	s.metrics.DiscoveryRuns.WithLabelValues(up.Name, "ok").Inc()
	if err := s.store.RecordUpstreamCheck(ctx, up.ID, time.Since(started), ""); err != nil {
		s.logger.WarnContext(ctx, "record upstream check", "error", err.Error())
	}
	if len(staleEnabled) > 0 {
		s.alerts.Dispatch(ctx, alerting.Event{
			Trigger: alerting.TriggerSystem, Severity: "warning", NotifyAdmins: true,
			Title: fmt.Sprintf("%d enabled model(s) on %s are no longer listed", len(staleEnabled), up.Name),
			Body: "These models stopped being listed and are marked stale, so requests to them, and to aliases, pools and routers that use them, fail until they are listed again: " +
				strings.Join(staleEnabled, ", ") + ". When a model is listed again it returns to the state it had. Review them from Admin → Models.",
		})
	}
	if res.New > 0 {
		s.alerts.Dispatch(ctx, alerting.Event{
			Trigger: alerting.TriggerSystem, Severity: "info", NotifyAdmins: true,
			Title: fmt.Sprintf("%d new model(s) discovered on %s", res.New, up.Name),
			Body:  "Review and enable them from Admin → Models. New models stay disabled until an administrator approves them.",
		})
	}
	return res
}

// configuredModels lists the administrator-made models of an upstream whose
// adapter uses them: custom engine templates or ComfyUI workflow templates.
// A custom engine template that no longer parses is skipped (and logged)
// rather than failing the whole upstream.
func (s *Service) configuredModels(ctx context.Context, up *store.Upstream) ([]adapter.DiscoveredModel, error) {
	if up.AdapterType == adapter.CustomEngineType {
		rows, err := s.store.ListCustomEngineModels(ctx, up.ID)
		if err != nil {
			return nil, err
		}
		out := make([]adapter.DiscoveredModel, 0, len(rows))
		for _, m := range rows {
			tmpl, err := customengine.Parse([]byte(m.Template))
			if err != nil {
				s.logger.WarnContext(ctx, "skip custom engine model with an unreadable template",
					"upstream_id", up.ID, "model", m.Name, "error", err.Error())
				continue
			}
			out = append(out, adapter.CustomEngineModel(m.Name, tmpl.Modalities.In, tmpl.Modalities.Out))
		}
		return out, nil
	}
	workflows, err := s.store.ComfyWorkflowsForUpstream(ctx, up.ID)
	if err != nil {
		return nil, err
	}
	out := make([]adapter.DiscoveredModel, 0, len(workflows))
	for _, w := range workflows {
		out = append(out, adapter.ComfyUIModel(w.Name, w.Modality))
	}
	return out, nil
}

func (s *Service) fail(ctx context.Context, up *store.Upstream, res Result, cause error, started time.Time) Result {
	res.Error = cause.Error()
	res.DurationMs = time.Since(started).Milliseconds()
	s.metrics.DiscoveryRuns.WithLabelValues(up.Name, "error").Inc()
	s.metrics.UpstreamErrors.WithLabelValues(up.Name, "discovery").Inc()
	if err := s.store.RecordUpstreamCheck(ctx, up.ID, time.Since(started), cause.Error()); err != nil {
		s.logger.WarnContext(ctx, "record upstream check", "error", err.Error())
	}

	var mine streak
	if prev, ok := s.failures.Load(up.ID); ok {
		mine = prev.(streak)
	}
	mine.failed++
	count := mine.failed
	// The replicas count together, so that all of them hide and offer the
	// upstream's models in Chat at the same moment.
	if shared, counted, err := s.store.CountFailedScheduledCheck(ctx, store.UpstreamCheck(up.ID), s.replica, cause.Error(), s.EffectiveInterval(ctx)); err != nil {
		s.logger.WarnContext(ctx, "count failed upstream check", "error", err.Error())
	} else {
		count = shared
		mine.compare(shared, counted)
	}
	s.failures.Store(up.ID, mine)
	// Alert only once the failure looks persistent, so a single blip stays quiet.
	// Every replica runs discovery, so the alert is claimed cluster-wide:
	// the replica that sees the third failure sends it, once per outage
	// (re-announced after upstreamDownWindow if it is still down).
	if count >= store.NotRespondingAfter && s.claimUpstreamDown(ctx, upstreamDownKey(up.ID), count) {
		s.alerts.Dispatch(ctx, alerting.Event{
			Trigger: alerting.TriggerUpstreamDown, Severity: "critical", NotifyAdmins: true,
			Title: "Upstream " + up.Name + " is unreachable",
			Body:  "Model discovery has failed " + timesInWords(count) + " times in a row. Last error: " + cause.Error(),
		})
	}
	// Another replica's successes keep the shared count low while this one
	// has lost its way to the upstream: its share of the requests fails.
	if mine.cutOff() && s.claimUpstreamDown(ctx, upstreamCutOffKey(up.ID), mine.alone) {
		host, _ := os.Hostname()
		s.alerts.Dispatch(ctx, alerting.Event{
			Trigger: alerting.TriggerUpstreamDown, Severity: "critical", NotifyAdmins: true,
			Title: "Upstream " + up.Name + " is unreachable from one Janus replica",
			Body: "Model discovery has failed " + timesInWords(mine.alone) + " times in a row on replica " + host + ", while another replica reaches the upstream. " +
				"Requests this replica sends there may fail. Check its network, DNS and outbound rules. Last error: " + cause.Error(),
		})
	}
	s.logger.WarnContext(ctx, "model discovery failed", "upstream", up.Name, "error", cause.Error(), "consecutive_failures", max(count, mine.failed))
	return res
}

// upstreamDownWindow bounds one "upstream unreachable" claim.
const upstreamDownWindow = 24 * time.Hour

func upstreamDownKey(id string) string { return "upstream_down:" + id }

// upstreamCutOffKey is the claim for an upstream that some replica reaches and
// another does not. It is a claim of its own, so that the healthy replicas'
// successes do not free it, and an outage for everyone is still announced.
func upstreamCutOffKey(id string) string { return "upstream_cut_off:" + id }

// streak is a replica's own failed checks of one upstream in a row.
type streak struct {
	failed int
	// shared is the count of all replicas after the last of them. It starts
	// over when another replica reaches the upstream, which cleared counts;
	// alone is how many failed while the shared count stayed low.
	shared, cleared, alone int
	// wasCutOff: at some point of the streak cutOff was true.
	wasCutOff bool
}

// compare takes in the shared count after one more failure. One that was not
// counted is another replica's failure too: no sign that it reaches the
// upstream, although the count did not go up.
func (k *streak) compare(shared int, counted bool) {
	if shared >= store.NotRespondingAfter {
		k.shared, k.cleared, k.alone = shared, 0, 0 // down for everyone
		return
	}
	if !counted {
		k.shared = shared
		return
	}
	if shared <= k.shared {
		k.cleared++
	}
	k.shared, k.alone = shared, k.alone+1
	k.wasCutOff = k.wasCutOff || k.cutOff()
}

// cutOff reports that this replica cannot reach what another one can. The
// count starting over once is not enough: editing the upstream does that too.
func (k streak) cutOff() bool { return k.alone >= store.NotRespondingAfter && k.cleared > 1 }

func timesInWords(n int) string {
	if n == store.NotRespondingAfter {
		return "three"
	}
	return strconv.Itoa(n)
}

// claimUpstreamDown reports whether this replica sends the alert. A database
// error sends it anyway (an outage must never be silent), but only on the
// third failure, not on every run that follows.
func (s *Service) claimUpstreamDown(ctx context.Context, key string, failures int) bool {
	ok, err := s.store.ClaimAlert(ctx, key, upstreamDownWindow)
	if err != nil {
		s.logger.WarnContext(ctx, "claim upstream alert", "error", err.Error())
		return failures == store.NotRespondingAfter
	}
	return ok
}

// Start runs discovery immediately and then on the configured interval until
// the context is canceled.
func (s *Service) Start(ctx context.Context, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.Run(ctx)
		for {
			// The next run is anchored to the LAST run, not to "now", so a
			// wake that shortens the interval below the time already
			// elapsed runs discovery immediately instead of restarting the
			// wait, and a wake that lengthens it simply waits out the
			// remainder of the new interval.
			next := s.LastRun().Add(s.EffectiveInterval(ctx))
			if retry := s.retryTime(); retry.After(next) {
				next = retry
			}
			wait := time.Until(next)
			if wait < 0 {
				wait = 0
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.wake:
				timer.Stop()
				continue
			case <-timer.C:
				s.Run(ctx)
			}
		}
	}()
}
