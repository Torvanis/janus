package store

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/torvanis/janus/internal/capability"
)

// KnownModel is one model row as discovery last left it, for telling whether
// a poll says anything new about it.
type KnownModel struct {
	model  *Model
	raw    string // metadata_json as stored
	before string // status_before_stale
	stamp  string // rate_effective_from as stored
	cols   map[string]int64
	csv    string // modalities as stored
}

// KnownModels reads every model row of one upstream, by name.
func (s *Store) KnownModels(ctx context.Context, upstreamID string) (map[string]*KnownModel, error) {
	out := map[string]*KnownModel{}
	err := s.scanAll(ctx, func(scan func(...any) error) error {
		k := &KnownModel{model: &Model{}}
		var caps string
		var window, in, cost, cached, w5, w1 int64
		if err := scan(&k.model.ID, &k.model.Name, &k.model.Status, &k.before, &k.csv, &k.raw, &caps, &k.stamp, &window, &in, &cost, &cached, &w5, &w1); err != nil {
			return err
		}
		if k.model.readMetadata(k.raw) != nil || k.model.readCapabilities(caps) != nil {
			return nil // not known: the write path reports what is wrong
		}
		k.cols = map[string]int64{"context_window": window, "rate_in_nanousd": in, "rate_out_nanousd": cost, "rate_cached_nanousd": cached,
			"rate_cache_write_5m_nanousd": w5, "rate_cache_write_1h_nanousd": w1}
		out[k.model.Name] = k
		return nil
	}, `SELECT id, name, status, status_before_stale, modalities, metadata_json, capabilities_json, rate_effective_from,
		context_window, rate_in_nanousd, rate_out_nanousd, rate_cached_nanousd, rate_cache_write_5m_nanousd, rate_cache_write_1h_nanousd
		FROM model WHERE upstream_id = ?`, upstreamID)
	return out, err
}

// Unchanged reports that UpsertDiscoveredMetadata and
// SetDiscoveredCapabilities with these values would leave the row as it is
// (its discovery time aside). It mirrors what they write; anything it cannot
// be sure of counts as changed. facts may be edited, as SetProvider does.
func (k *KnownModel) Unchanged(modalities []string, automatic AutomaticMetadata, facts capability.Facts) bool {
	if k == nil || k.model.Status == ModelStale || k.before != "" {
		return false
	}
	if kind := k.model.capabilityState.AdminMediaModality(); kind != "" {
		modalities = []string{kind}
	}
	if strings.Join(modalities, ",") != k.csv {
		return false
	}
	state := k.model.capabilityState
	if state.SetProvider(facts) {
		return false
	}
	if len(automatic.Upstream) > 0 && automatic.UpstreamReadAt == "" {
		automatic.UpstreamReadAt = metadataDay(nowUTC())
	}
	next := *k.model
	next.metadataState.AutomaticMetadata = automatic
	if next.metadataState.Overrides == nil {
		next.metadataState.Overrides = map[string]*int64{}
	}
	raw, err := json.Marshal(next.metadataState)
	if err != nil || string(raw) != k.raw {
		return false
	}
	// The columns follow from the metadata; a version that derives them
	// differently must still write them once.
	next.resolveMetadata()
	known := false
	for key, f := range next.Metadata {
		if f.Value != nil && key != "context_window" {
			known = true
		}
		if !slices.Contains(metadataFields, key) {
			continue
		}
		v := int64(0)
		if f.Value != nil {
			v = *f.Value
		}
		if v != k.cols[key] {
			return false
		}
	}
	return known || k.stamp == ""
}

// TouchDiscoveredModels records that the upstream still lists these models.
func (s *Store) TouchDiscoveredModels(ctx context.Context, upstreamID string, names []string) error {
	now := FormatTime(nowUTC())
	for batch := range slices.Chunk(names, 500) {
		args := append([]any{now, upstreamID}, toArgs(batch)...)
		if err := s.exec(ctx, `UPDATE model SET discovered_at = ? WHERE upstream_id = ? AND name IN (`+placeholders(len(batch))+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}
