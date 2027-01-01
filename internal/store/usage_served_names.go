package store

import (
	"context"
	"sync"
	"time"
)

// servedNameTTL is how long the model behind a recorded name is remembered.
// Which model a name belonged to in the past does not change; the bound only
// lets a name that was never served be looked at again.
const servedNameTTL = 10 * time.Minute

// servedNameCache remembers which catalog model usage recorded under a name
// that is no longer in the catalog belongs to ("" = no request with that name
// ever reached a catalog model: a made-up name).
type servedNameCache struct {
	mu   sync.Mutex
	at   map[string]time.Time
	byID map[string]string // recorded name -> model id
}

func (c *servedNameCache) missing(names []string, now time.Time) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []string{}
	for _, n := range names {
		if at, ok := c.at[n]; !ok || now.Sub(at) > servedNameTTL {
			out = append(out, n)
		}
	}
	return out
}

func (c *servedNameCache) put(names []string, ids map[string]string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Callers choose the names they send, so the cache is bounded.
	if c.at == nil || len(c.at) > 10000 {
		c.at, c.byID = map[string]time.Time{}, map[string]string{}
	}
	for _, n := range names {
		c.at[n], c.byID[n] = now, ids[n]
	}
}

func (c *servedNameCache) ids(names []string) map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]string{}
	for _, n := range names {
		if id := c.byID[n]; id != "" {
			out[n] = id
		}
	}
	return out
}

// servedNamesOf maps each row's name that is not in valid to the current name
// of the catalog model it was recorded for. A model whose row is gone keeps
// the recorded name. Names no model ever answered to are absent; so is every
// name when the lookup fails, which only leaves the rows out as before.
func (s *Store) servedNamesOf(ctx context.Context, valid map[string]struct{}, items []Breakdown) map[string]string {
	names := []string{}
	seen := map[string]bool{}
	for _, b := range items {
		if _, ok := valid[b.Key]; !ok && b.Key != "" && !seen[b.Key] {
			seen[b.Key] = true
			names = append(names, b.Key)
		}
	}
	if len(names) == 0 {
		return nil
	}
	out, err := s.servedModelNames(ctx, names)
	if err != nil {
		s.logger().WarnContext(ctx, "model breakdown: could not look up earlier model names", "error", err.Error())
	}
	return out
}

func (s *Store) servedModelNames(ctx context.Context, names []string) (map[string]string, error) {
	now := nowUTC()
	cache := s.servedNames
	if cache == nil {
		cache = &servedNameCache{}
	}
	if missing := cache.missing(names, now); len(missing) > 0 {
		ids, err := s.recordedModelIDs(ctx, missing)
		if err != nil {
			return nil, err
		}
		cache.put(missing, ids, now)
	}
	ids := cache.ids(names)
	if len(ids) == 0 {
		return nil, nil
	}
	want := []string{}
	for _, id := range ids {
		want = append(want, id)
	}
	current := map[string]string{}
	if err := s.scanIn(ctx, reportUnique(want), func(scan func(...any) error) error {
		var id string
		var m Model
		if err := scan(&id, &m.Name, &m.DisplayName); err != nil {
			return err
		}
		current[id] = m.PublicName()
		return nil
	}, `SELECT id, name, display_name FROM model WHERE id IN (`, ``); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for name, id := range ids {
		if out[name] = current[id]; out[name] == "" {
			out[name] = name
		}
	}
	return out, nil
}

// recordedModelIDs finds, for each name, the catalog model it was last
// recorded for. Whole settled hours come from the report cube (a fraction of
// the request log's size), the rest from the log.
func (s *Store) recordedModelIDs(ctx context.Context, names []string) (map[string]string, error) {
	cov, err := s.ReportCubeCoverage(ctx)
	if err != nil {
		return nil, err
	}
	ids, last := map[string]string{}, map[string]string{}
	add := func(scan func(...any) error) error {
		var name, id, at string
		if err := scan(&name, &id, &at); err != nil {
			return err
		}
		if at > last[name] {
			ids[name], last[name] = id, at
		}
		return nil
	}
	since := ""
	if cov.Initialized && cov.BackfillDone {
		if err := s.scanIn(ctx, names, add, `SELECT model_name, model_id, MAX(bucket) FROM report_cube_hourly
			WHERE model_id <> '' AND model_name IN (`, ` GROUP BY model_name, model_id`); err != nil {
			return nil, err
		}
		since = ` AND created_at >= '` + FormatTime(cov.To) + `'`
	}
	err = s.scanIn(ctx, names, add, `SELECT model_name, model_id, MAX(created_at) FROM usage_event
		WHERE model_id <> ''`+since+` AND model_name IN (`, ` GROUP BY model_name, model_id`)
	return ids, err
}
