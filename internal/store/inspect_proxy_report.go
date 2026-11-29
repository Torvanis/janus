package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// InspectProxyFilter narrows a listing of observed calls. Empty fields
// match everything. Decision "none" matches calls no policy check ran on.
type InspectProxyFilter struct {
	Since          time.Time
	UserID         string
	ServiceTokenID string
	Provider       string
	ClientApp      string
	Decision       string
	Limit          int
	Offset         int
}

// InspectProxyEventRow is an observed call with the person (or service
// token) it belongs to, for listings.
type InspectProxyEventRow struct {
	InspectProxyEvent
	UserName         string `json:"user_name"`
	UserEmail        string `json:"user_email"`
	ServiceTokenName string `json:"service_token_name,omitempty"`
}

func (f InspectProxyFilter) where() (string, []any) {
	var conds []string
	var args []any
	if !f.Since.IsZero() {
		conds = append(conds, "e.created_at >= ?")
		args = append(args, FormatTime(f.Since))
	}
	if f.UserID != "" {
		conds = append(conds, "e.user_id = ?")
		args = append(args, f.UserID)
	}
	if f.ServiceTokenID != "" {
		conds = append(conds, "e.service_token_id = ?")
		args = append(args, f.ServiceTokenID)
	}
	if f.Provider != "" {
		conds = append(conds, "e.provider = ?")
		args = append(args, f.Provider)
	}
	if f.ClientApp != "" {
		conds = append(conds, "e.client_app = ?")
		args = append(args, f.ClientApp)
	}
	switch f.Decision {
	case "":
	case "none":
		conds = append(conds, "e.decision = ''")
	default:
		conds = append(conds, "e.decision = ?")
		args = append(args, f.Decision)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// eventColumnsAs prefixes every inspect_proxy_event column with alias.
func eventColumnsAs(alias string) string {
	cols := strings.Split(inspectProxyColumns, ",")
	for i, c := range cols {
		cols[i] = alias + "." + strings.TrimSpace(c)
	}
	return strings.Join(cols, ", ")
}

// FilterInspectProxyEvents returns one page of observed calls, newest
// first, with the person or service token named, and the total number of
// calls the filter matches. Limit is 1–200 (default 50).
func (s *Store) FilterInspectProxyEvents(ctx context.Context, f InspectProxyFilter) ([]*InspectProxyEventRow, int, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	where, args := f.where()
	var total int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM inspect_proxy_event e`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count inspect proxy events: %w", err)
	}
	q := `SELECT ` + eventColumnsAs("e") + `, COALESCE(u.name,''), COALESCE(u.email,''), COALESCE(st.name,'')
		FROM inspect_proxy_event e
		LEFT JOIN app_user u ON u.id = e.user_id
		LEFT JOIN service_token st ON st.id = e.service_token_id` + where +
		` ORDER BY e.created_at DESC, e.id DESC LIMIT ? OFFSET ?`
	rows, err := s.query(ctx, q, append(args, f.Limit, f.Offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("list inspect proxy events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []*InspectProxyEventRow{}
	for rows.Next() {
		var r InspectProxyEventRow
		e := &r.InspectProxyEvent
		var created string
		var streaming, reported int
		if err := rows.Scan(&e.ID, &created, &e.UserID, &e.TokenID, &e.ServiceTokenID, &e.Host, &e.Method, &e.Path,
			&e.Provider, &e.Protocol, &e.BillingMode, &e.ClientApp, &e.UserAgent, &e.ClientIP, &e.RequestedModel,
			&streaming, &e.HTTPStatus, &e.RequestBytes, &e.ResponseBytes, &e.TokensIn, &e.TokensOut, &e.TokensCached,
			&e.TokensCacheWrite5m, &e.TokensCacheWrite1h, &reported, &e.FinishReason, &e.CredentialKind,
			&e.CredentialFingerprint, &e.ProviderAccountID, &e.ProviderSessionID, &e.LatencyMs, &e.TTFBMs,
			&e.ObserveNote, &e.Decision, &e.PolicyReason, &r.UserName, &r.UserEmail, &r.ServiceTokenName); err != nil {
			return nil, 0, fmt.Errorf("scan inspect proxy event: %w", err)
		}
		e.CreatedAt = ParseTime(created)
		e.Streaming = streaming != 0
		e.UsageReported = reported != 0
		out = append(out, &r)
	}
	return out, total, rows.Err()
}

// InspectProxyTally is the count and token totals of a set of observed
// calls. Token sums cover only the calls whose provider reported usage
// (UsageReported of them); a call without usage adds nothing, so a tally
// with UsageReported 0 has unknown tokens, not zero.
type InspectProxyTally struct {
	Requests      int64     `json:"requests"`
	Blocked       int64     `json:"blocked"`
	Errors        int64     `json:"errors"`
	UsageReported int64     `json:"usage_reported"`
	TokensIn      int64     `json:"tokens_in"`
	TokensOut     int64     `json:"tokens_out"`
	TokensCached  int64     `json:"tokens_cached"`
	CacheWrite    int64     `json:"tokens_cache_write"`
	LastSeen      time.Time `json:"last_seen"`
}

// InspectProxyGroup is a tally for one value of a breakdown (a person, a
// provider, a client app).
type InspectProxyGroup struct {
	Key string `json:"key"`
	// Name and Email name a person; ServiceToken names a service token.
	Name         string `json:"name,omitempty"`
	Email        string `json:"email,omitempty"`
	ServiceToken string `json:"service_token,omitempty"`
	InspectProxyTally
}

// InspectProxyReasonCount is how many calls were blocked for one reason.
type InspectProxyReasonCount struct {
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// InspectProxySummary is the activity report of the inspecting proxy
// since a point in time.
type InspectProxySummary struct {
	Since       time.Time                 `json:"since"`
	Totals      InspectProxyTally         `json:"totals"`
	People      int64                     `json:"people"`
	ByPerson    []InspectProxyGroup       `json:"by_person"`
	ByProvider  []InspectProxyGroup       `json:"by_provider"`
	ByClientApp []InspectProxyGroup       `json:"by_client_app"`
	BlockedBy   []InspectProxyReasonCount `json:"blocked_by_reason"`
}

const inspectTallyColumns = `COUNT(*),
	COALESCE(SUM(CASE WHEN e.decision = 'block' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN e.decision = 'error' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(e.usage_reported), 0),
	COALESCE(SUM(e.tokens_in), 0), COALESCE(SUM(e.tokens_out), 0), COALESCE(SUM(e.tokens_cached), 0),
	COALESCE(SUM(e.tokens_cache_write_5m + e.tokens_cache_write_1h), 0),
	COALESCE(MAX(e.created_at), '')`

func scanTally(dest []any, t *InspectProxyTally, last *string) []any {
	return append(dest, &t.Requests, &t.Blocked, &t.Errors, &t.UsageReported, &t.TokensIn, &t.TokensOut,
		&t.TokensCached, &t.CacheWrite, last)
}

// inspectSummaryGroupLimit bounds each breakdown; the busiest come first.
const inspectSummaryGroupLimit = 100

// SummarizeInspectProxy tallies the calls observed since the given time:
// totals, per person, per provider, per client app, and blocks by reason.
func (s *Store) SummarizeInspectProxy(ctx context.Context, since time.Time) (*InspectProxySummary, error) {
	out := &InspectProxySummary{Since: since.UTC(), ByPerson: []InspectProxyGroup{}, ByProvider: []InspectProxyGroup{},
		ByClientApp: []InspectProxyGroup{}, BlockedBy: []InspectProxyReasonCount{}}
	cutoff := FormatTime(since)

	var last string
	if err := s.queryRow(ctx, `SELECT `+inspectTallyColumns+` FROM inspect_proxy_event e WHERE e.created_at >= ?`, cutoff).
		Scan(scanTally(nil, &out.Totals, &last)...); err != nil {
		return nil, fmt.Errorf("inspect proxy totals: %w", err)
	}
	out.Totals.LastSeen = ParseTime(last)
	if err := s.queryRow(ctx, `SELECT COUNT(DISTINCT user_id) FROM inspect_proxy_event WHERE created_at >= ? AND user_id <> ''`, cutoff).
		Scan(&out.People); err != nil {
		return nil, fmt.Errorf("inspect proxy people: %w", err)
	}

	rows, err := s.query(ctx, `SELECT e.user_id, e.service_token_id, COALESCE(u.name,''), COALESCE(u.email,''), COALESCE(st.name,''), `+
		inspectTallyColumns+`
		FROM inspect_proxy_event e
		LEFT JOIN app_user u ON u.id = e.user_id
		LEFT JOIN service_token st ON st.id = e.service_token_id
		WHERE e.created_at >= ?
		GROUP BY e.user_id, e.service_token_id, u.name, u.email, st.name
		ORDER BY COUNT(*) DESC, e.user_id LIMIT ?`, cutoff, inspectSummaryGroupLimit)
	if err != nil {
		return nil, fmt.Errorf("inspect proxy by person: %w", err)
	}
	for rows.Next() {
		var g InspectProxyGroup
		var userID, svcID string
		if err := rows.Scan(scanTally([]any{&userID, &svcID, &g.Name, &g.Email, &g.ServiceToken}, &g.InspectProxyTally, &last)...); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan inspect proxy by person: %w", err)
		}
		g.Key = userID
		if userID == "" && svcID != "" {
			g.Key = "service:" + svcID
		}
		g.LastSeen = ParseTime(last)
		out.ByPerson = append(out.ByPerson, g)
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}

	for _, b := range []struct {
		col  string
		dest *[]InspectProxyGroup
	}{{"provider", &out.ByProvider}, {"client_app", &out.ByClientApp}} {
		rows, err := s.query(ctx, `SELECT e.`+b.col+`, `+inspectTallyColumns+` FROM inspect_proxy_event e
			WHERE e.created_at >= ? GROUP BY e.`+b.col+` ORDER BY COUNT(*) DESC, e.`+b.col+` LIMIT ?`, cutoff, inspectSummaryGroupLimit)
		if err != nil {
			return nil, fmt.Errorf("inspect proxy by %s: %w", b.col, err)
		}
		for rows.Next() {
			var g InspectProxyGroup
			if err := rows.Scan(scanTally([]any{&g.Key}, &g.InspectProxyTally, &last)...); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan inspect proxy by %s: %w", b.col, err)
			}
			g.LastSeen = ParseTime(last)
			*b.dest = append(*b.dest, g)
		}
		if err := closeRows(rows); err != nil {
			return nil, err
		}
	}

	rows, err = s.query(ctx, `SELECT policy_reason, COUNT(*) FROM inspect_proxy_event
		WHERE created_at >= ? AND decision = 'block' GROUP BY policy_reason ORDER BY COUNT(*) DESC, policy_reason`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("inspect proxy blocks by reason: %w", err)
	}
	for rows.Next() {
		var r InspectProxyReasonCount
		if err := rows.Scan(&r.Reason, &r.Count); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan inspect proxy block reason: %w", err)
		}
		out.BlockedBy = append(out.BlockedBy, r)
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}
	return out, nil
}

type rowsCloser interface {
	Err() error
	Close() error
}

func closeRows(rows rowsCloser) error {
	err := rows.Err()
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	return err
}
