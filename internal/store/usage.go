package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const usageColumns = `id, created_at, user_id, service_token_id, token_id, team_ids, upstream_id, model_id, model_name,
	requested_model_name, endpoint_path,
	http_method, modality, streaming, request_bytes, response_bytes, attachment_count, tokens_in, tokens_out,
	tokens_cached, tokens_cache_write_5m, tokens_cache_write_1h, token_accounting_method, cost_nanousd,
	finish_reason, http_status, latency_ms, ttfb_ms,
	upstream_latency_ms, client_user_agent, client_ip, x_forwarded_for, referer, client_app, error_code, quota_violated,
	blocking_rule_id, request_id, tokens_in_per_second, tokens_out_per_second, throughput_source, fallback_reason,
	secgw_action, secgw_violations, subscription_id, reasoning_adjustment, pool_reason, pool_attempts,
	classifier_ms, classifier_calls, classification, managed_model_id, route_reason, served_managed_model_id,
	chat_message_id, chat_subcall, voice_call_id, billed_unit, billed_quantity, billed_line, estimated_cost_nanousd,
	media_kind, media_count, media_seconds, billing_detail, refused, run_model_id, run_model_name`

// InsertUsageEvent appends a metering record with the team context admitted
// for the request (empty = Personal). The current roster is never consulted,
// and the write takes no row lock shared with other requests.
// CostNano is stored unchanged, including in local-only mode.
func (s *Store) InsertUsageEvent(ctx context.Context, e *UsageEvent) error {
	if e.ID == "" {
		e.ID = NewID()
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = nowUTC()
	}
	return s.insertUsageEvent(ctx, e)
}

func usageArgs(e *UsageEvent) []any {
	return storableArgs(usageArgsRaw(e))
}

// storableArgs makes every text value safe to insert on both databases:
// invalid UTF-8 becomes U+FFFD and NUL bytes are dropped. Several usage
// fields carry text a caller chose (path, headers, model name), and
// PostgreSQL refuses a row containing either, which would lose the record of
// a request that has already been served and billed by the provider.
func storableArgs(args []any) []any {
	for i, a := range args {
		if v, ok := a.(string); ok {
			if !utf8.ValidString(v) {
				v = strings.ToValidUTF8(v, "\uFFFD")
			}
			if strings.IndexByte(v, 0) >= 0 {
				v = strings.ReplaceAll(v, "\x00", "")
			}
			args[i] = v
		}
	}
	return args
}

// recordedName drops control characters from a model name a caller chose:
// they show as nothing on a page and break files.
func recordedName(v string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, v)
}

func usageArgsRaw(e *UsageEvent) []any {
	return []any{e.ID, FormatTime(e.CreatedAt), e.UserID, e.ServiceTokenID, e.TokenID, e.TeamIDs, e.UpstreamID, e.ModelID, recordedName(e.ModelName),
		recordedName(e.RequestedModelName), e.EndpointPath, e.HTTPMethod, e.Modality, boolInt(e.Streaming), e.RequestBytes, e.ResponseBytes,
		e.AttachmentCount, e.TokensIn, e.TokensOut, e.TokensCached, e.TokensCacheWrite5m, e.TokensCacheWrite1h,
		e.AccountingMode, e.CostNano, e.FinishReason,
		e.HTTPStatus, e.LatencyMs, e.TTFBMs, e.UpstreamMs, e.UserAgent, e.ClientIP, e.XForwardedFor, e.Referer,
		e.ClientApp, e.ErrorCode, boolInt(e.QuotaViolated), e.BlockingRuleID, e.RequestID,
		e.TokensInPerSecond, e.TokensOutPerSecond, e.ThroughputSource, e.FallbackReason,
		e.SecgwAction, e.SecgwViolations, e.SubscriptionID, e.ReasoningAdjustment, e.PoolReason, e.PoolAttempts,
		e.ClassifierMs, e.ClassifierCalls, e.Classification, e.ManagedModelID, e.RouteReason, e.ServedManagedModelID,
		e.ChatMessageID, boolInt(e.ChatSubcall), e.VoiceCallID, e.BilledUnit, e.BilledQuantity, e.BilledLine, nullableInt64(e.EstimatedCostNano),
		e.MediaKind, e.MediaCount, e.MediaSeconds, billingDetailText(e.BillingDetail), boolInt(e.Refused),
		e.RunModelID, recordedName(e.RunModelName)}
}

// nullableInt64 stores a nil pointer as SQL NULL.
func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func (s *Store) insertUsageEvent(ctx context.Context, e *UsageEvent) error {
	var written func()
	err := s.writeTx(ctx, func(s *Store) error {
		args := usageArgs(e)
		if err := s.exec(ctx, `INSERT INTO usage_event (`+usageColumns+`) VALUES (`+placeholders(len(args))+`)`, args...); err != nil {
			return err
		}
		if err := s.insertReportingFact(ctx, e); err != nil {
			return err
		}
		// Last, so the shared counter rows are locked only for the commit.
		var err error
		written, err = s.addLedgers(ctx, e)
		return err
	})
	if err == nil {
		written()
	}
	return err
}

// InsertUsageEventIfAbsent writes a metering record unless a row with the same
// ID already exists, and reports whether it wrote one. It is the retry form of
// InsertUsageEvent: when an earlier attempt failed on a lost connection the
// commit may or may not have happened, and re-running a plain INSERT would
// either fail on the primary key or, worse, be retried with a new ID and count
// the request twice. The event's ID is fixed before the first attempt, so
// "already there" means that attempt committed; usage_event, its reporting
// snapshot and its quota counters are written in one transaction, so those
// exist too (the counters' new values are then not known here: Ledger stays
// unwritten).
func (s *Store) InsertUsageEventIfAbsent(ctx context.Context, e *UsageEvent) (bool, error) {
	if e.ID == "" {
		e.ID = NewID()
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = nowUTC()
	}
	inserted := false
	written := func() {}
	err := s.writeTx(ctx, func(s *Store) error {
		args := usageArgs(e)
		res, err := s.runner(ctx).ExecContext(ctx, s.rebind(`INSERT INTO usage_event (`+usageColumns+`) VALUES (`+placeholders(len(args))+`) ON CONFLICT (id) DO NOTHING`), args...)
		if err != nil {
			return fmt.Errorf("exec: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("rows affected: %w", err)
		}
		if n == 0 {
			return nil
		}
		inserted = true
		if err := s.insertReportingFact(ctx, e); err != nil {
			return err
		}
		written, err = s.addLedgers(ctx, e)
		return err
	})
	if err != nil {
		return false, err
	}
	written()
	return inserted, nil
}

// usageBatchRows bounds one multi-row INSERT: 58 columns x 200 rows stays far
// below PostgreSQL's 65535 and SQLite's 32766 bind-parameter limits.
const usageBatchRows = 200

// InsertUsageEvents writes many metering records in one transaction with
// multi-row INSERTs, for performance mode's batched writer. asyncCommit asks
// PostgreSQL not to wait for the WAL flush (SET LOCAL synchronous_commit=off):
// a database crash can lose the last ~0.5 s of committed rows, never corrupt
// them. All-or-nothing: on error nothing in the batch is written.
func (s *Store) InsertUsageEvents(ctx context.Context, events []*UsageEvent, asyncCommit bool) error {
	if len(events) == 0 {
		return nil
	}
	for _, e := range events {
		if e.ID == "" {
			e.ID = NewID()
		}
		if e.CreatedAt.IsZero() {
			e.CreatedAt = nowUTC()
		}
	}
	var written func()
	err := s.writeTx(ctx, func(s *Store) error {
		if asyncCommit && s.dialect == DialectPostgres {
			if err := s.exec(ctx, `SET LOCAL synchronous_commit TO OFF`); err != nil {
				return err
			}
		}
		for start := 0; start < len(events); start += usageBatchRows {
			chunk := events[start:min(start+usageBatchRows, len(events))]
			var usage, facts []any
			var usageRows, factRows []string
			for _, e := range chunk {
				a := usageArgs(e)
				usage = append(usage, a...)
				usageRows = append(usageRows, "("+placeholders(len(a))+")")
				f, err := reportingFactArgs(e)
				if err != nil {
					return err
				}
				facts = append(facts, f...)
				factRows = append(factRows, "("+placeholders(len(f))+")")
			}
			if err := s.exec(ctx, `INSERT INTO usage_event (`+usageColumns+`) VALUES `+strings.Join(usageRows, ","), usage...); err != nil {
				return err
			}
			if err := s.exec(ctx, `INSERT INTO reporting_usage_snapshot (`+reportingFactColumns+`) VALUES `+strings.Join(factRows, ","), facts...); err != nil {
				return fmt.Errorf("insert reporting snapshot: %w", err)
			}
		}
		var err error
		written, err = s.addLedgers(ctx, events...)
		return err
	})
	if err == nil {
		written()
	}
	return err
}

func scanUsage(scan func(...any) error) (*UsageEvent, error) {
	var e UsageEvent
	var created string
	var streaming, violated, subcall, refused int
	var estimate sql.NullInt64
	var billingDetail string
	if err := scan(&e.ID, &created, &e.UserID, &e.ServiceTokenID, &e.TokenID, &e.TeamIDs, &e.UpstreamID, &e.ModelID, &e.ModelName,
		&e.RequestedModelName, &e.EndpointPath, &e.HTTPMethod, &e.Modality, &streaming, &e.RequestBytes, &e.ResponseBytes,
		&e.AttachmentCount, &e.TokensIn, &e.TokensOut, &e.TokensCached, &e.TokensCacheWrite5m, &e.TokensCacheWrite1h,
		&e.AccountingMode, &e.CostNano,
		&e.FinishReason, &e.HTTPStatus, &e.LatencyMs, &e.TTFBMs, &e.UpstreamMs, &e.UserAgent, &e.ClientIP,
		&e.XForwardedFor, &e.Referer, &e.ClientApp, &e.ErrorCode, &violated, &e.BlockingRuleID, &e.RequestID,
		&e.TokensInPerSecond, &e.TokensOutPerSecond, &e.ThroughputSource, &e.FallbackReason,
		&e.SecgwAction, &e.SecgwViolations, &e.SubscriptionID, &e.ReasoningAdjustment, &e.PoolReason, &e.PoolAttempts,
		&e.ClassifierMs, &e.ClassifierCalls, &e.Classification, &e.ManagedModelID, &e.RouteReason, &e.ServedManagedModelID,
		&e.ChatMessageID, &subcall, &e.VoiceCallID, &e.BilledUnit, &e.BilledQuantity, &e.BilledLine, &estimate,
		&e.MediaKind, &e.MediaCount, &e.MediaSeconds, &billingDetail, &refused,
		&e.RunModelID, &e.RunModelName); err != nil {
		return nil, err
	}
	e.BillingDetail = readBillingDetail(billingDetail)
	if estimate.Valid {
		e.EstimatedCostNano = &estimate.Int64
	}
	e.CreatedAt = ParseTime(created)
	e.Streaming = streaming == 1
	e.QuotaViolated = violated == 1
	e.ChatSubcall = subcall == 1
	e.Refused = refused == 1
	return &e, nil
}

// PrincipalFilter selects which kind of principal's traffic a query covers.
// It is the single vocabulary every report uses to say whether service-token
// usage belongs in its answer.
type PrincipalFilter string

const (
	// PrincipalAny counts every request regardless of who made it. This is
	// the org-wide view: admin overview, org pulse, analytics, totals.
	PrincipalAny PrincipalFilter = ""
	// PrincipalUsers counts only human-attributed traffic. This is what
	// people-oriented reports (top users, per-user leaderboards) use, and it
	// is what excludes service tokens from them.
	PrincipalUsers PrincipalFilter = "users"
	// PrincipalServiceTokens counts only service-token traffic, for the
	// service-token detail and leaderboard surfaces.
	PrincipalServiceTokens PrincipalFilter = "service_tokens"
)

// clause renders the principal restriction. Service-token events carry an
// empty user_id and a non-empty service_token_id, and user events the reverse,
// so the split is a simple structural test rather than a join.
func (p PrincipalFilter) clause() string {
	switch p {
	case PrincipalUsers:
		return "service_token_id = ''"
	case PrincipalServiceTokens:
		return "service_token_id <> ''"
	default:
		return ""
	}
}

// RequestFilter narrows a request-log query.
type RequestFilter struct {
	UserID   string
	TokenID  string
	TeamIDs  []string
	Model    string
	Modality string
	Status   string // "success" | "error" | exact code
	// Accounting narrows to one token_accounting_method (usage.Accounting*),
	// e.g. "unmetered_modality" to list the requests behind a metering gap.
	Accounting string
	Start      time.Time
	End        time.Time
	Sort       string
	Limit      int
	Offset     int
	// SkipTotal leaves out the total count (ListRequests returns -1 for
	// it). "Recent requests" panels show a few newest rows and never the
	// total; counting every matching event to show five was the slow part
	// of the dashboards on a cold database cache.
	SkipTotal bool
	// CountUpTo stops the count one past this number, which then stands for
	// "more than CountUpTo" (0: count them all).
	CountUpTo int
	// ServiceTokenID narrows to one integration credential's traffic.
	ServiceTokenID string
	// RequestID narrows to one request: the caller's row and the calls
	// Janus made for it (which share its request_id).
	RequestID string
	// VoiceCallID narrows to one voice call: its own row and the requests
	// made for it.
	VoiceCallID string
	// Principal restricts the log to one kind of principal. The default
	// (PrincipalAny) shows everything the other filters allow.
	Principal PrincipalFilter
	// Token-size thresholds. Each is a strict comparison applied only when
	// non-nil, so "greater than 1,000" and "smaller than 1,000" are both
	// expressible and 0 remains a meaningful bound ("smaller than 0" matches
	// nothing; "greater than 0" excludes untokenised rows).
	TokensInGT  *int64
	TokensInLT  *int64
	TokensOutGT *int64
	TokensOutLT *int64
	// IncludeInternal keeps the gateway's own platform-overhead calls in the
	// list. Classifier calls are written as usage events sharing the caller's
	// request_id so cost is attributable, but they are not requests anyone
	// made: listing them flat makes one chat look like two or three rows and
	// buries the user's own traffic. Default false hides them; the Requests
	// page exposes a "show gateway internals" toggle rather than hiding them
	// outright, and a request's drawer always shows its own classifier runs.
	IncludeInternal bool
	// Source narrows by who paid: "subscription" keeps only requests served
	// by a user's own connected plan, "organization" excludes them.
	Source string
	// Classified narrows by Usage insights label: a category slug,
	// "category/subcategory", ClassifiedAny or ClassifiedNone.
	Classified string
	// ModelKey narrows to one model the way the reports' model dimension
	// reads it: model_id, or model_name when the request has no model id.
	ModelKey string
}

// InternalClientApp marks usage events the gateway generated for itself
// (security classifier calls today). Metered as platform overhead, never
// against the caller's quota.
const InternalClientApp = "janus-security-gateway"

// InternalRoutingClientApp marks auto-routing's own calls (evaluation
// answers from the default model and the judge's verdicts). Like security
// classifier calls they carry the caller's request_id so their cost is
// attributable, are platform overhead, and are hidden from the request log
// by default.
const InternalRoutingClientApp = "janus-auto-routing"

// InternalProbeClientApp marks the tiny requests a capability probe sends a
// model to measure what it can do. Platform overhead, hidden from the
// request log by default, charged to no one's quota.
const InternalProbeClientApp = "janus-capability-probe"

// requestSortOrder maps the request-log sort vocabulary to an ORDER BY
// expression. Every key has a `<key>_asc` ascending twin except "time", whose
// ascending form keeps the historical "oldest" name.
func requestSortOrder(sort string) string {
	switch sort {
	case "latency":
		return "latency_ms DESC, created_at DESC, id DESC"
	case "latency_asc":
		return "latency_ms ASC, created_at DESC, id DESC"
	case "cost":
		return "cost_nanousd DESC, created_at DESC, id DESC"
	case "cost_asc":
		return "cost_nanousd ASC, created_at DESC, id DESC"
	case "tokens_in":
		return "tokens_in DESC, created_at DESC, id DESC"
	case "tokens_in_asc":
		return "tokens_in ASC, created_at DESC, id DESC"
	case "tokens_out":
		return "tokens_out DESC, created_at DESC, id DESC"
	case "tokens_out_asc":
		return "tokens_out ASC, created_at DESC, id DESC"
	case "model":
		return "model_name DESC, created_at DESC, id DESC"
	case "model_asc":
		return "model_name ASC, created_at DESC, id DESC"
	case "modality":
		return "modality DESC, created_at DESC, id DESC"
	case "modality_asc":
		return "modality ASC, created_at DESC, id DESC"
	case "status":
		return "http_status DESC, created_at DESC, id DESC"
	case "status_asc":
		return "http_status ASC, created_at DESC, id DESC"
	case "ttfb":
		return "ttfb_ms DESC, created_at DESC, id DESC"
	case "ttfb_asc":
		return "ttfb_ms ASC, created_at DESC, id DESC"
	case "classifier":
		return "classifier_ms DESC, created_at DESC, id DESC"
	case "classifier_asc":
		return "classifier_ms ASC, created_at DESC, id DESC"
	case "oldest":
		return "created_at ASC, id ASC"
	default:
		return "created_at DESC, id DESC"
	}
}

// RequestFacet is one (modality, model) pair seen in a request-log scope,
// with how many requests it had. The request log builds its kind and model
// filters from these so they offer only what actually happened.
type RequestFacet struct {
	Modality string `json:"modality"`
	Model    string `json:"model"`
	Count    int64  `json:"count"`
}

// RequestFacets counts requests per (modality, model) under the filter's
// scope (who, range, internal rows) but ignores its modality, model and
// paging, so picking one kind still lists every other kind to switch to.
func (s *Store) RequestFacets(ctx context.Context, f RequestFilter) ([]RequestFacet, error) {
	f.Modality, f.Model, f.Sort, f.Limit, f.Offset = "", "", "", 0, 0
	clause, args := f.clause()
	rows, err := s.query(ctx, `SELECT modality, model_name, COUNT(*) FROM usage_event WHERE `+clause+
		` GROUP BY modality, model_name ORDER BY COUNT(*) DESC LIMIT 2000`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []RequestFacet{}
	for rows.Next() {
		var fc RequestFacet
		if err := rows.Scan(&fc.Modality, &fc.Model, &fc.Count); err != nil {
			return nil, err
		}
		out = append(out, fc)
	}
	return out, rows.Err()
}

func usageTeamClause(teamIDs []string) (string, []any) {
	if len(teamIDs) == 0 {
		return "", nil
	}
	parts := []string{}
	args := []any{}
	escape := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")
	for _, id := range teamIDs {
		if id == "" || strings.Contains(id, ",") {
			continue
		}
		parts = append(parts, "(',' || team_ids || ',') LIKE ? ESCAPE '!'")
		args = append(args, "%,"+escape.Replace(id)+",%")
	}
	if len(parts) == 0 {
		return "1=0", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

func (f RequestFilter) clause() (string, []any) {
	where := []string{"1=1"}
	args := []any{}
	if clause, teamArgs := usageTeamClause(f.TeamIDs); clause != "" {
		where = append(where, clause)
		args = append(args, teamArgs...)
	}
	if f.UserID != "" {
		where = append(where, "user_id = ?")
		args = append(args, f.UserID)
	}
	if f.ServiceTokenID != "" {
		where = append(where, "service_token_id = ?")
		args = append(args, f.ServiceTokenID)
	}
	if p := f.Principal.clause(); p != "" {
		where = append(where, p)
	}
	if f.TokenID != "" {
		where = append(where, "token_id = ?")
		args = append(args, f.TokenID)
	}
	if f.RequestID != "" {
		where = append(where, "request_id = ?")
		args = append(args, f.RequestID)
	}
	if f.VoiceCallID != "" {
		// "<> ''" lets PostgreSQL use the index of requests in a call.
		where = append(where, "voice_call_id = ? AND voice_call_id <> ''")
		args = append(args, f.VoiceCallID)
	}
	if f.Model != "" {
		where = append(where, "model_name = ?")
		args = append(args, f.Model)
	}
	if f.ModelKey != "" {
		where = append(where, "(model_id = ? OR (model_id = '' AND model_name = ?))")
		args = append(args, f.ModelKey, f.ModelKey)
	}
	if f.Modality != "" {
		where = append(where, "modality = ?")
		args = append(args, f.Modality)
	}
	if !f.IncludeInternal {
		where = append(where, "NOT ("+runSQL("client_app")+")")
	}
	switch f.Source {
	case "subscription":
		where = append(where, "subscription_id <> ''")
	case "organization":
		where = append(where, "subscription_id = ''")
	}
	if f.Accounting != "" {
		where = append(where, "token_accounting_method = ?")
		args = append(args, f.Accounting)
	}
	if clause, cargs := classifiedWhere(f.Classified); clause != "" {
		where = append(where, clause)
		args = append(args, cargs...)
	}
	switch f.Status {
	case "success":
		// 101 is a voice call that took place.
		where = append(where, "((http_status >= 200 AND http_status < 300) OR (http_status = 101 AND error_code = ''))")
	case "error":
		where = append(where, ErrorStatusSQL)
	case "stopped":
		where = append(where, "http_status = 499")
	case "":
	default:
		where = append(where, "http_status = ?")
		args = append(args, f.Status)
	}
	if !f.Start.IsZero() {
		where = append(where, "created_at >= ?")
		args = append(args, FormatTime(f.Start))
	}
	if !f.End.IsZero() {
		where = append(where, "created_at <= ?")
		args = append(args, FormatTime(f.End))
	}
	if f.TokensInGT != nil {
		where = append(where, "tokens_in > ?")
		args = append(args, *f.TokensInGT)
	}
	if f.TokensInLT != nil {
		where = append(where, "tokens_in < ?")
		args = append(args, *f.TokensInLT)
	}
	if f.TokensOutGT != nil {
		where = append(where, "tokens_out > ?")
		args = append(args, *f.TokensOutGT)
	}
	if f.TokensOutLT != nil {
		where = append(where, "tokens_out < ?")
		args = append(args, *f.TokensOutLT)
	}
	return strings.Join(where, " AND "), args
}

// ListRequests returns a filtered page of usage events plus the total count
// (-1 when f.SkipTotal).
func (s *Store) ListRequests(ctx context.Context, f RequestFilter) ([]*UsageEvent, int, error) {
	clause, args := f.clause()
	total := -1
	if !f.SkipTotal {
		count, countArgs := `SELECT COUNT(*) FROM usage_event WHERE `+clause, slices.Clone(args)
		if f.CountUpTo > 0 {
			count = `SELECT COUNT(*) FROM (SELECT 1 FROM usage_event WHERE ` + clause + ` LIMIT ?) AS counted`
			countArgs = append(countArgs, f.CountUpTo+1)
		}
		if err := s.queryRow(ctx, count, countArgs...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("count requests: %w", err)
		}
	}
	order := requestSortOrder(f.Sort)
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.query(ctx, `SELECT `+usageColumns+` FROM usage_event WHERE `+clause+` ORDER BY `+order+` LIMIT ? OFFSET ?`,
		append(args, limit, f.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	out := []*UsageEvent{}
	for rows.Next() {
		e, err := scanUsage(rows.Scan)
		if err != nil {
			return nil, 0, fmt.Errorf("scan usage event: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := rows.Close(); err != nil {
		return nil, 0, err
	}
	if err := s.attachUsageTeamNames(ctx, out); err != nil {
		return nil, 0, err
	}
	if err := s.attachQuotingUpstreamNames(ctx, out); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// UsageEventByID loads one usage event, or ErrNotFound.
func (s *Store) UsageEventByID(ctx context.Context, id string) (*UsageEvent, error) {
	e, err := scanUsage(s.queryRow(ctx, `SELECT `+usageColumns+` FROM usage_event WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("usage event by id: %w", err)
	}
	if err := s.attachUsageTeamNames(ctx, []*UsageEvent{e}); err != nil {
		return nil, err
	}
	if err := s.attachQuotingUpstreamNames(ctx, []*UsageEvent{e}); err != nil {
		return nil, err
	}
	return e, nil
}

// Totals is an aggregate over a set of usage events.
//
// TokensIn is the whole prompt (cached tokens and cache writes are parts of
// it, for every provider: see UsageEvent.TokensIn), so the one canonical
// cache-hit rate is tokens_cached / tokens_in, undefined when tokens_in is
// zero. Events recorded before migration 0013 contribute zero to both
// cache-write sums.
type Totals struct {
	TokensIn           int64 `json:"tokens_in"`
	TokensOut          int64 `json:"tokens_out"`
	TokensCached       int64 `json:"tokens_cached"`
	TokensCacheWrite5m int64 `json:"tokens_cache_write_5m"`
	TokensCacheWrite1h int64 `json:"tokens_cache_write_1h"`
	CostNano           int64 `json:"cost_nanousd"`
	Requests           int64 `json:"request_count"`
	ErrorCount         int64 `json:"error_count"`
	// ClassifierRuns counts the calls Janus made for itself in the scope;
	// they are in the tokens and the cost, never in Requests or ErrorCount.
	ClassifierRuns     int64 `json:"classifier_runs"`
	ClassifierCostNano int64 `json:"classifier_cost_nanousd"`
}

// Ranking metrics accepted by BreakdownUsage. Token volume (tokens_out) is
// the default so leaderboards emphasize usage rather than spend.
const (
	BreakdownMetricTokensOut = "tokens_out"
	BreakdownMetricCost      = "cost"
	BreakdownMetricRequests  = "requests"
)

// Breakdown is one labeled slice of an aggregate.
type Breakdown struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Totals Totals `json:"totals"`
}

// UsageScope selects which events an aggregate covers.
type UsageScope struct {
	// TeamIDs matches recorded snapshots, never the current membership roster.
	TeamIDs []string
	UserID  string
	UserIDs []string
	TokenID string
	Start   time.Time
	End     time.Time
	// ServiceTokenID narrows an aggregate to one integration credential,
	// which is what the per-service-token detail page reports on.
	ServiceTokenID string
	// RequestedModelName narrows an aggregate to the alias a caller actually
	// asked for. Managed-model reporting needs this because the event's
	// model_name deliberately records the underlying model that ran, so
	// "usage of current-best" is only answerable from the requested name.
	RequestedModelName string
	// Principal decides whether service-token traffic is in scope. Leave it
	// at the PrincipalAny default for org-wide reporting (admin overview,
	// org pulse, analytics); set PrincipalUsers for people-oriented reports
	// so integration traffic never appears in a leaderboard of humans.
	Principal PrincipalFilter
}

func (u UsageScope) clause() (string, []any) {
	where, args := u.dimClause()
	parts := []string{where}
	if !u.Start.IsZero() {
		parts = append(parts, "created_at >= ?")
		args = append(args, FormatTime(u.Start))
	}
	if !u.End.IsZero() {
		parts = append(parts, "created_at <= ?")
		args = append(args, FormatTime(u.End))
	}
	return strings.Join(parts, " AND "), args
}

// dimClause is clause without the time window. Every column it filters on
// is carried by usage_rollup as well as usage_event.
func (u UsageScope) dimClause() (string, []any) {
	where := []string{"1=1"}
	args := []any{}
	if clause, teamArgs := usageTeamClause(u.TeamIDs); clause != "" {
		where = append(where, clause)
		args = append(args, teamArgs...)
	}
	if u.UserID != "" {
		where = append(where, "user_id = ?")
		args = append(args, u.UserID)
	}
	if u.ServiceTokenID != "" {
		where = append(where, "service_token_id = ?")
		args = append(args, u.ServiceTokenID)
	}
	if u.RequestedModelName != "" {
		where = append(where, "requested_model_name = ?")
		args = append(args, u.RequestedModelName)
	}
	if p := u.Principal.clause(); p != "" {
		where = append(where, p)
	}
	if u.TokenID != "" {
		where = append(where, "token_id = ?")
		args = append(args, u.TokenID)
	}
	if len(u.UserIDs) > 0 {
		where = append(where, "user_id IN ("+placeholders(len(u.UserIDs))+")")
		args = append(args, toArgs(u.UserIDs)...)
	}
	return strings.Join(where, " AND "), args
}

// CountDistinctPrincipals reports how many distinct principals generated
// traffic in a scope. A service-token event carries an empty user_id and a
// non-empty service_token_id (and vice versa), so counting distinct non-empty
// values of each column and summing them yields "how many separate callers",
// whether they are people, integrations, or both.
func (s *Store) CountDistinctPrincipals(ctx context.Context, scope UsageScope) (int64, error) {
	src, args, err := s.usageSource(ctx, scope, false)
	if err != nil {
		return 0, err
	}
	var users, tokens int64
	err = s.queryRow(ctx, `SELECT
		COUNT(DISTINCT CASE WHEN user_id <> '' THEN user_id END),
		COUNT(DISTINCT CASE WHEN service_token_id <> '' THEN service_token_id END)
		FROM `+src, args...).Scan(&users, &tokens)
	if err != nil {
		return 0, fmt.Errorf("count distinct principals: %w", err)
	}
	return users + tokens, nil
}

// AggregateUsage computes headline totals for a scope.
func (s *Store) AggregateUsage(ctx context.Context, scope UsageScope) (Totals, error) {
	var t Totals
	src, args, err := s.usageSource(ctx, scope, false)
	if err != nil {
		return t, err
	}
	err = s.queryRow(ctx, `SELECT `+srcTotalsExpr+` FROM `+src, args...).
		Scan(&t.TokensIn, &t.TokensOut, &t.TokensCached, &t.TokensCacheWrite5m, &t.TokensCacheWrite1h,
			&t.CostNano, &t.Requests, &t.ErrorCount, &t.ClassifierRuns, &t.ClassifierCostNano)
	if err != nil {
		return t, fmt.Errorf("aggregate usage: %w", err)
	}
	return t, nil
}

// BreakdownUsage groups a scope by one dimension: model, modality, token,
// upstream, or user. The optional metric parameter controls the ranking:
// "tokens_out" (the default when omitted or empty), "cost", or "requests".
//
// It returns the 50 largest rows; BreakdownUsageAll returns every one.
func (s *Store) BreakdownUsage(ctx context.Context, scope UsageScope, dimension string, metric ...string) ([]Breakdown, error) {
	return s.breakdownUsage(ctx, scope, dimension, " LIMIT 50", metric...)
}

// BreakdownUsageAll is BreakdownUsage without the cut at 50 rows, for a scope
// that bounds the answer itself (the members of one team): a page that fills
// missing rows with zero must not be given a cut list.
func (s *Store) BreakdownUsageAll(ctx context.Context, scope UsageScope, dimension string, metric ...string) ([]Breakdown, error) {
	return s.breakdownUsage(ctx, scope, dimension, "", metric...)
}

func (s *Store) breakdownUsage(ctx context.Context, scope UsageScope, dimension, limit string, metric ...string) ([]Breakdown, error) {
	column := map[string]string{
		"model":         "model_name",
		"modality":      "modality",
		"token":         "token_id",
		"upstream":      "upstream_id",
		"user":          "user_id",
		"status":        "http_status",
		"endpoint":      "endpoint_path",
		"service_token": "service_token_id",
		// requested_model reports which managed-model alias callers asked
		// for. It is deliberately separate from the "model" dimension, which
		// keeps reporting the underlying models that actually ran.
		"requested_model": "requested_model_name",
	}[dimension]
	if column == "" {
		return nil, fmt.Errorf("unsupported breakdown dimension %q", dimension)
	}
	// A breakdown BY user is a people-oriented report by definition, so it
	// excludes service-token traffic unless the caller has deliberately asked
	// for another principal scope. This is the single place the "top users
	// never includes service tokens" rule is enforced, so no caller can
	// forget it. Conversely a breakdown by service_token implies that scope.
	if dimension == "user" && scope.Principal == PrincipalAny {
		scope.Principal = PrincipalUsers
	}
	if dimension == "service_token" && scope.Principal == PrincipalAny {
		scope.Principal = PrincipalServiceTokens
	}
	// Token volume is the default ranking metric for breakdowns; "cost" and
	// "requests" remain available for surfaces that emphasize spend or volume
	// of calls.
	rank := BreakdownMetricTokensOut
	if len(metric) > 0 && metric[0] != "" {
		rank = metric[0]
	}
	_, rolled := rollupDimension[dimension]
	orderExpr := map[string]string{
		BreakdownMetricTokensOut: "SUM(tokens_out)",
		BreakdownMetricCost:      "SUM(cost_nanousd)",
		BreakdownMetricRequests:  "SUM(request_count)",
	}[rank]
	if orderExpr == "" {
		return nil, fmt.Errorf("unsupported breakdown metric %q", rank)
	}
	var src string
	var args []any
	var err error
	if rolled {
		// The rollup carries this dimension: aggregate settled hours from it.
		src, args, err = s.usageSource(ctx, scope, false)
	} else {
		src, args, err = s.breakdownSource(ctx, scope, column)
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.query(ctx, `SELECT `+column+`, `+srcTotalsExpr+` FROM `+src+
		` GROUP BY `+column+` ORDER BY `+orderExpr+` DESC, SUM(request_count) DESC`+limit, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Breakdown{}
	for rows.Next() {
		var b Breakdown
		var key any
		if err := rows.Scan(&key, &b.Totals.TokensIn, &b.Totals.TokensOut, &b.Totals.TokensCached,
			&b.Totals.TokensCacheWrite5m, &b.Totals.TokensCacheWrite1h,
			&b.Totals.CostNano, &b.Totals.Requests, &b.Totals.ErrorCount,
			&b.Totals.ClassifierRuns, &b.Totals.ClassifierCostNano); err != nil {
			return nil, fmt.Errorf("scan breakdown: %w", err)
		}
		b.Key = fmt.Sprintf("%v", key)
		b.Label = b.Key
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	return s.labelBreakdown(ctx, dimension, scope, rank, out), nil
}

// labelBreakdown resolves human-readable labels for a breakdown. For the model
// dimension it additionally filters the rows against the model catalog: usage
// events keep whatever model name the caller sent (including invalid ones),
// and those must never surface on usage graphs — they are logged instead.
func (s *Store) labelBreakdown(ctx context.Context, dimension string, scope UsageScope, rank string, items []Breakdown) []Breakdown {
	if dimension == "model" {
		return s.filterModelBreakdown(ctx, scope, rank, items)
	}
	var userNames map[string]string
	if dimension == "user" {
		ids := make([]string, 0, len(items))
		for _, b := range items {
			ids = append(ids, b.Key)
		}
		if names, err := s.userDisplayNames(ctx, ids); err == nil {
			userNames = names
		}
	}
	// Service-token names are resolved in one query rather than per row: a
	// leaderboard of 50 integrations should not issue 50 lookups.
	var serviceTokenNames map[string]string
	if dimension == "service_token" {
		if names, err := s.ServiceTokenNames(ctx); err == nil {
			serviceTokenNames = names
		}
	}
	filtered := items[:0]
	for i := range items {
		switch dimension {
		case "user":
			if name, ok := userNames[items[i].Key]; ok {
				items[i].Label = name
			} else {
				items[i].Label = "Unknown user"
			}
		case "service_token":
			if name, ok := serviceTokenNames[items[i].Key]; ok {
				items[i].Label = name
			} else {
				// A token deleted from the table (should not happen — they
				// are revoked, never deleted) still has history; label it
				// honestly rather than showing a raw id.
				items[i].Label = "Deleted service token"
			}
		case "requested_model":
			// Only alias-addressed requests populate this column; the empty
			// key means "addressed the model directly" and is not a row.
			if items[i].Key == "" {
				continue
			}
		case "token":
			if t, err := s.TokenByID(ctx, items[i].Key); err == nil && t.Description != "" {
				items[i].Label = t.Description
			} else if items[i].Key == "" {
				items[i].Label = "Browser session"
			}
		case "upstream":
			if u, err := s.UpstreamByID(ctx, items[i].Key); err == nil {
				items[i].Label = u.Name
			}
		}
		filtered = append(filtered, items[i])
	}
	return filtered
}

// catalogModelNames returns every name a catalogued model answers to — its
// native upstream name plus its display-name alias when set — across all
// curation statuses, plus every managed-model alias name. Models on deleted
// upstreams are no longer part of the catalog. Usage events record
// PublicName() (the display name when set, the native name otherwise), so this
// set covers every value a legitimate request can have written to
// usage_event.model_name.
//
// Managed-model names are included because a caller may address an alias and,
// while the resulting event records the UNDERLYING model's name, an alias name
// that also matches a real model's name must not be treated as uncatalogued.
func (s *Store) catalogModelNames(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.query(ctx, `SELECT m.name, m.display_name FROM model m
		JOIN upstream u ON u.id = m.upstream_id WHERE u.deleted_at = ''`)
	if err != nil {
		return nil, fmt.Errorf("load model catalog names: %w", err)
	}
	defer func() { _ = rows.Close() }()
	names := map[string]struct{}{}
	for rows.Next() {
		var name, display string
		if err := rows.Scan(&name, &display); err != nil {
			return nil, fmt.Errorf("scan model catalog name: %w", err)
		}
		names[name] = struct{}{}
		if display != "" {
			names[display] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	managed, err := s.ManagedModelNames(ctx)
	if err != nil {
		return nil, err
	}
	for name := range managed {
		names[name] = struct{}{}
	}
	// Personal-subscription models (my/<provider>/<model>) have no catalog
	// row; they are legitimate exactly when a request was served through a
	// connected subscription, which is what subscription_id records. Typos
	// of the prefix still carry no subscription_id and are still dropped.
	personal, err := s.query(ctx, `SELECT DISTINCT model_name FROM usage_event WHERE subscription_id <> ''`)
	if err != nil {
		return nil, fmt.Errorf("load personal subscription model names: %w", err)
	}
	defer func() { _ = personal.Close() }()
	for personal.Next() {
		var name string
		if err := personal.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan personal subscription model name: %w", err)
		}
		names[name] = struct{}{}
	}
	if err := personal.Err(); err != nil {
		return nil, err
	}
	return names, nil
}

// filterModelBreakdown keeps only breakdown rows whose model name exists in
// the model catalog, or was served under that name before the model was
// renamed or its provider removed (those rows are shown under the model's
// current name). Requests made with invalid model identifiers are stored
// in usage_event verbatim for auditing, but they must never appear on usage
// graphs — each dropped name is logged at warn level with its scope context
// instead. When the catalog itself cannot be read the rows pass through
// unfiltered: a transient catalog error must not blank every dashboard.
func (s *Store) filterModelBreakdown(ctx context.Context, scope UsageScope, rank string, items []Breakdown) []Breakdown {
	valid, err := s.catalogModelNames(ctx)
	if err != nil {
		s.logger().WarnContext(ctx, "model breakdown: could not load the model catalog; returning unfiltered results",
			"error", err.Error())
		return items
	}
	served := s.servedNamesOf(ctx, valid, items)
	out := items[:0]
	at := map[string]int{}
	folded := false
	for _, item := range items {
		name, ok := item.Key, true
		if _, known := valid[item.Key]; !known {
			name, ok = served[item.Key]
		}
		if ok {
			if i, dup := at[name]; dup {
				out[i].Totals = out[i].Totals.plus(item.Totals)
				folded = true
				continue
			}
			at[name] = len(out)
			item.Key, item.Label = name, name
			out = append(out, item)
			continue
		}
		s.logger().WarnContext(ctx, "model breakdown: dropped model name not present in the model catalog",
			"model_name", item.Key,
			"request_count", item.Totals.Requests,
			"user_id", scope.UserID,
			"token_id", scope.TokenID,
			"window_start", formatOptionalTime(scope.Start),
			"window_end", formatOptionalTime(scope.End),
		)
	}
	if folded {
		sortBreakdown(out, rank)
	}
	return out
}

func (t Totals) plus(b Totals) Totals {
	t.TokensIn += b.TokensIn
	t.TokensOut += b.TokensOut
	t.TokensCached += b.TokensCached
	t.TokensCacheWrite5m += b.TokensCacheWrite5m
	t.TokensCacheWrite1h += b.TokensCacheWrite1h
	t.CostNano += b.CostNano
	t.Requests += b.Requests
	t.ErrorCount += b.ErrorCount
	t.ClassifierRuns += b.ClassifierRuns
	t.ClassifierCostNano += b.ClassifierCostNano
	return t
}

// sortBreakdown ranks rows like BreakdownUsage's ORDER BY.
func sortBreakdown(items []Breakdown, rank string) {
	value := func(t Totals) int64 {
		switch rank {
		case BreakdownMetricCost:
			return t.CostNano
		case BreakdownMetricRequests:
			return t.Requests
		}
		return t.TokensOut
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i].Totals, items[j].Totals
		if value(a) != value(b) {
			return value(a) > value(b)
		}
		return a.Requests > b.Requests
	})
}

// formatOptionalTime renders a scope bound, keeping zero values readable.
func formatOptionalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return FormatTime(t)
}

func displayName(u *User) string {
	if u.Name != "" {
		return u.Name
	}
	return u.Email
}

// userDisplayNames is displayName for many people in one read.
func (s *Store) userDisplayNames(ctx context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	err := s.scanIn(ctx, ids, func(scan func(...any) error) error {
		var id string
		var u User
		if err := scan(&id, &u.Name, &u.Email); err != nil {
			return err
		}
		out[id] = displayName(&u)
		return nil
	}, `SELECT id, name, email FROM app_user WHERE id IN (`, ``)
	return out, err
}

// TimePoint is one bucket in a time series.
type TimePoint struct {
	Bucket string `json:"bucket"`
	Totals Totals `json:"totals"`
}

// UsageSeries buckets a scope into fixed-width time slices. Bucketing is done in
// Go so the SQL stays identical across both supported engines.
func (s *Store) UsageSeries(ctx context.Context, scope UsageScope, bucket time.Duration, buckets int) ([]TimePoint, error) {
	if bucket <= 0 || buckets <= 0 {
		return nil, fmt.Errorf("usage series requires a positive bucket size and count")
	}
	end := scope.End
	if end.IsZero() {
		end = nowUTC()
	}
	// Hour-multiple buckets end on an hour boundary so whole rollup hours fall
	// in exactly one bucket; the window itself still ends at end.
	grid := end
	hourly := bucket >= time.Hour && bucket%time.Hour == 0
	if hourly {
		grid = ceilHour(end)
	}
	start := grid.Add(-bucket * time.Duration(buckets))
	if scope.Start.After(start) {
		start = scope.Start
	}
	sc := scope
	sc.Start, sc.End = start, end
	src, args, err := s.usageSource(ctx, sc, !hourly)
	if err != nil {
		return nil, err
	}
	rows, err := s.query(ctx, `SELECT t, SUM(tokens_in), SUM(tokens_out), SUM(tokens_cached),
		SUM(tokens_cache_write_5m), SUM(tokens_cache_write_1h), SUM(cost_nanousd), SUM(request_count), SUM(error_count),
		SUM(run_count), SUM(run_cost_nanousd)
		FROM `+src+` GROUP BY t`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	series := make([]TimePoint, buckets)
	for i := range series {
		series[i].Bucket = FormatTime(grid.Add(-bucket * time.Duration(buckets-i-1)).Truncate(time.Second))
	}
	for rows.Next() {
		var created string
		var in, out, cached, cacheWrite5m, cacheWrite1h, cost, requests, errs, runs, runCost int64
		if err := rows.Scan(&created, &in, &out, &cached, &cacheWrite5m, &cacheWrite1h, &cost, &requests, &errs, &runs, &runCost); err != nil {
			return nil, fmt.Errorf("scan series row: %w", err)
		}
		ts := ParseTime(created)
		if hourly && ts.Equal(floorHour(ts)) {
			// A rollup hour [h, h+1) (or an event exactly on the hour) lies
			// wholly inside one bucket on the hour-aligned grid.
			ts = ts.Add(time.Nanosecond)
		}
		idx := buckets - 1 - int(grid.Sub(ts)/bucket)
		if idx < 0 || idx >= buckets {
			continue
		}
		p := &series[idx].Totals
		p.TokensIn += in
		p.TokensOut += out
		p.TokensCached += cached
		p.TokensCacheWrite5m += cacheWrite5m
		p.TokensCacheWrite1h += cacheWrite1h
		p.CostNano += cost
		p.Requests += requests
		p.ErrorCount += errs
		p.ClassifierRuns += runs
		p.ClassifierCostNano += runCost
	}
	return series, rows.Err()
}

// SumMetricSince computes the value of a quota metric over a window. It is the
// durable fallback used when the in-memory ledger is unavailable.
func (s *Store) SumMetricSince(ctx context.Context, subjectType, subjectID, modelID, metric string, since time.Time) (int64, error) {
	query, args, err := s.metricSumSQL(ctx, subjectType, subjectID, modelID, metric, since)
	if err != nil || query == "" {
		return 0, err
	}
	var total int64
	if err := s.queryRow(ctx, query, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("sum quota metric: %w", err)
	}
	return total, nil
}

// metricSumSQL is SumMetricSince's statement; "" for a team without members.
func (s *Store) metricSumSQL(ctx context.Context, subjectType, subjectID, modelID, metric string, since time.Time) (string, []any, error) {
	expr, mediaKind, ok := quotaMetricSQL(metric)
	if !ok {
		return "", nil, fmt.Errorf("unsupported quota metric %q", metric)
	}
	where := []string{"created_at >= ?"}
	args := []any{FormatTime(since)}
	if mediaKind != "" {
		where = append(where, "media_kind = ?")
		args = append(args, mediaKind)
	}
	switch subjectType {
	case "user":
		where = append(where, "user_id = ?")
		args = append(args, subjectID)
	case "service_token":
		// A service-token quota bounds one integration credential. This is
		// the control that stops a runaway unattended agent, so it is scoped
		// exactly like a user quota but on the other principal column.
		where = append(where, "service_token_id = ?")
		args = append(args, subjectID)
	case "team":
		members, err := s.TeamMemberIDs(ctx, subjectID)
		if err != nil || len(members) == 0 {
			return "", nil, err
		}
		where = append(where, "user_id IN ("+placeholders(len(members))+")")
		args = append(args, toArgs(members)...)
	}
	if modelID != "" {
		// A rule scoped to a managed model (alias or router) counts the
		// traffic addressed to it, and an alias also the traffic a router
		// route served through it; a rule on a catalog model counts what
		// that model served, however it was addressed.
		where = append(where, "(model_id = ? OR managed_model_id = ? OR served_managed_model_id = ?)")
		args = append(args, modelID, modelID, modelID)
	}
	return `SELECT ` + expr + ` FROM usage_event WHERE ` + strings.Join(where, " AND "), args, nil
}

// PurgeUsageEvents deletes metering records older than the retention window.
func (s *Store) PurgeUsageEvents(ctx context.Context, before time.Time) (int64, error) {
	var n int64
	err := s.writeTx(ctx, func(s *Store) error {
		res, err := s.tx.ExecContext(ctx, s.rebind(`DELETE FROM usage_event WHERE created_at < ?`), FormatTime(before))
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		if err != nil {
			return err
		}
		// recorded_at is the event's created_at (reportingFactArgs), so the
		// same cutoff picks the snapshots of the events deleted above.
		if err := s.exec(ctx, `DELETE FROM reporting_usage_snapshot WHERE recorded_at < ?`, FormatTime(before)); err != nil {
			return err
		}
		if err := s.purgeRollupBefore(ctx, before); err != nil {
			return err
		}
		return s.exec(ctx, `INSERT INTO reporting_coverage (key, started_at) VALUES ('retention_before', ?)
   ON CONFLICT (key) DO UPDATE SET started_at = excluded.started_at
   WHERE reporting_coverage.started_at < excluded.started_at`, FormatTime(before))
	})
	if err != nil {
		return 0, fmt.Errorf("purge usage events: %w", err)
	}
	return n, nil
}

// AccountingGap is one model whose successful media responses were recorded
// unmetered (usage.AccountingUnmetered) within the window: the upstream
// returned no usage the adapter could read, so the requests carry zero tokens
// and zero cost. Each row is a configuration gap for the operator to close.
type AccountingGap struct {
	ModelName    string `json:"model_name"`
	UpstreamID   string `json:"upstream_id"`
	UpstreamName string `json:"upstream_name"`
	Modality     string `json:"modality"`
	// Accounting is unmetered_modality (nothing could be measured) or
	// measured_unpriced (measured, but the model has no price line).
	Accounting string    `json:"accounting"`
	Requests   int64     `json:"requests"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

// AccountingSummary rolls up how requests since a point in time were metered,
// for the System page's metering health tile.
type AccountingSummary struct {
	UpstreamReported     int64 `json:"upstream_reported"`
	UpstreamReportedCost int64 `json:"upstream_reported_cost"`
	ByteEstimated        int64 `json:"byte_estimated"`
	Unmetered            int64 `json:"unmetered"`
	// Measured counts requests billed by a measured unit and its price
	// line; MeasuredUnpriced those measured whose model has no line for
	// the unit (a missing price).
	Measured         int64 `json:"measured"`
	MeasuredUnpriced int64 `json:"measured_unpriced"`
	// Gaps lists the unmetered and unpriced models, most requests first.
	Gaps []AccountingGap `json:"gaps"`
}

// AccountingSummarySince aggregates token_accounting_method over successful
// requests since the given time.
func (s *Store) AccountingSummarySince(ctx context.Context, since time.Time) (AccountingSummary, error) {
	var out AccountingSummary
	// One read answers both parts: the counts per method, and per model for
	// the two methods that are gaps.
	const gap = `token_accounting_method IN ('unmetered_modality', 'measured_unpriced')`
	rows, err := s.query(ctx, `SELECT e.method, e.model_name, e.upstream_id, COALESCE(u.name, ''), e.modality, e.n, e.last FROM (
			SELECT token_accounting_method AS method, model_name, upstream_id, modality, SUM(n) AS n, MAX(last) AS last FROM (
				SELECT token_accounting_method, CASE WHEN `+gap+` THEN model_name ELSE '' END AS model_name,
					CASE WHEN `+gap+` THEN upstream_id ELSE '' END AS upstream_id,
					CASE WHEN `+gap+` THEN modality ELSE '' END AS modality, 1 AS n, created_at AS last
				FROM usage_event WHERE created_at >= ? AND http_status < 300) x
			GROUP BY token_accounting_method, model_name, upstream_id, modality) e
		LEFT JOIN upstream u ON u.id = e.upstream_id
		ORDER BY e.n DESC, e.model_name ASC`, FormatTime(since))
	if err != nil {
		return out, fmt.Errorf("accounting summary: %w", err)
	}
	defer rows.Close()
	out.Gaps = []AccountingGap{}
	for rows.Next() {
		var g AccountingGap
		var last string
		if err := rows.Scan(&g.Accounting, &g.ModelName, &g.UpstreamID, &g.UpstreamName, &g.Modality, &g.Requests, &last); err != nil {
			return out, err
		}
		n := g.Requests
		switch g.Accounting {
		case "upstream_reported":
			out.UpstreamReported = n
		case "upstream_reported_cost":
			out.UpstreamReportedCost = n
		case "byte_count_fallback":
			out.ByteEstimated = n
		case "unmetered_modality":
			out.Unmetered += n
		case "request_measured":
			out.Measured = n
		case "measured_unpriced":
			out.MeasuredUnpriced += n
		}
		if (g.Accounting == "unmetered_modality" || g.Accounting == "measured_unpriced") && len(out.Gaps) < 20 {
			g.LastSeenAt = ParseTime(last)
			out.Gaps = append(out.Gaps, g)
		}
	}
	return out, rows.Err()
}
