package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// managedReads is what resolving managed models (decorate) reads. For one
// managed model each question is one statement; bulkManagedReads answers
// them for a whole list from a fixed number of statements, so a listing
// costs the same whatever its size.
type managedReads struct {
	s    *Store
	bulk *managedBulk
}

type managedBulk struct {
	grants   map[string]int
	members  map[string][]PoolMember
	routers  map[string][2]string // mode, config
	managed  map[string]*ManagedModel
	models   map[string]*Model
	adapters map[string]string // upstream id -> adapter type, live upstreams
}

// scanAll runs a query and hands every row to each.
func (s *Store) scanAll(ctx context.Context, each func(scan func(...any) error) error, q string, args ...any) error {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := each(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}

// scanIn is scanAll over ids in batches: head ends in "IN (" and tail
// follows the closing parenthesis.
func (s *Store) scanIn(ctx context.Context, ids []string, each func(scan func(...any) error) error, head, tail string) error {
	for batch := range slices.Chunk(ids, 500) {
		if err := s.scanAll(ctx, each, head+placeholders(len(batch))+")"+tail, toArgs(batch)...); err != nil {
			return err
		}
	}
	return nil
}

// bulkManagedReads reads everything decorating list needs.
func (s *Store) bulkManagedReads(ctx context.Context, list []*ManagedModel) (*managedReads, error) {
	b := &managedBulk{grants: map[string]int{}, members: map[string][]PoolMember{}, routers: map[string][2]string{},
		managed: map[string]*ManagedModel{}, models: map[string]*Model{}, adapters: map[string]string{}}
	r := &managedReads{s: s, bulk: b}
	if len(list) == 0 {
		return r, nil
	}
	fail := func(what string, err error) (*managedReads, error) {
		return nil, fmt.Errorf("%s: %w", what, err)
	}

	if slices.ContainsFunc(list, func(m *ManagedModel) bool { return m.Kind == ManagedKindRouter }) {
		if err := s.scanAll(ctx, func(scan func(...any) error) error {
			var id, mode, raw string
			if err := scan(&id, &mode, &raw); err != nil {
				return err
			}
			b.routers[id] = [2]string{mode, raw}
			return nil
		}, `SELECT managed_model_id, mode, config FROM routing_router`); err != nil {
			return fail("load router configs", err)
		}
	}
	// A router's default may be an alias or pool outside the list.
	modelIDs, defaults := []string{}, []string{}
	for _, m := range list {
		modelIDs = append(modelIDs, m.TargetModelID, m.FallbackModelID)
		if m.Kind != ManagedKindRouter {
			continue
		}
		defaults = append(defaults, m.TargetModelID)
		if _, cfg, err := r.routerConfig(ctx, m.ID); err == nil {
			defaults = append(defaults, cfg.Default.ModelID)
		}
	}
	defaults = reportUnique(defaults)
	modelIDs = append(modelIDs, defaults...)
	if err := s.scanIn(ctx, defaults, func(scan func(...any) error) error {
		m, err := scanManagedModel(scan)
		if err != nil {
			return err
		}
		b.managed[m.ID] = m
		modelIDs = append(modelIDs, m.TargetModelID, m.FallbackModelID)
		return nil
	}, `SELECT `+managedModelColumns+` FROM managed_model WHERE id IN (`, ``); err != nil {
		return fail("load router defaults", err)
	}

	if err := s.scanAll(ctx, func(scan func(...any) error) error {
		var id string
		var n int
		if err := scan(&id, &n); err != nil {
			return err
		}
		b.grants[id] = n
		return nil
	}, `SELECT model_id, COUNT(*) FROM model_grant WHERE model_kind = ? GROUP BY model_id`, ModelKindManaged); err != nil {
		return fail("count managed model grants", err)
	}
	if err := s.scanAll(ctx, func(scan func(...any) error) error {
		var id string
		pm, err := scanPoolMember(func(dest ...any) error { return scan(append([]any{&id}, dest...)...) })
		if err != nil {
			return err
		}
		b.members[id] = append(b.members[id], pm)
		modelIDs = append(modelIDs, pm.ModelID)
		return nil
	}, `SELECT managed_model_id, `+poolMemberColumns+` FROM managed_model_target ORDER BY managed_model_id, position ASC, model_id ASC`); err != nil {
		return fail("load pool members", err)
	}
	if err := s.scanAll(ctx, func(scan func(...any) error) error {
		var id, adapterType string
		if err := scan(&id, &adapterType); err != nil {
			return err
		}
		b.adapters[id] = adapterType
		return nil
	}, `SELECT id, adapter_type FROM upstream WHERE deleted_at = ''`); err != nil {
		return fail("load upstream adapters", err)
	}
	if err := s.scanIn(ctx, reportUnique(modelIDs), func(scan func(...any) error) error {
		m, err := scanModel(scan)
		if err != nil {
			return err
		}
		b.models[m.ID] = m
		return nil
	}, modelSelect+` WHERE m.id IN (`, ``); err != nil {
		return fail("load managed model targets", err)
	}
	return r, nil
}

func (r *managedReads) grantCount(ctx context.Context, id string) (int, error) {
	if r.bulk != nil {
		return r.bulk.grants[id], nil
	}
	var n int
	if err := r.s.queryRow(ctx,
		`SELECT COUNT(*) FROM model_grant WHERE model_id = ? AND model_kind = ?`,
		id, ModelKindManaged).Scan(&n); err != nil {
		return 0, fmt.Errorf("count managed model grants: %w", err)
	}
	return n, nil
}

const poolMemberColumns = `model_id, weight, priority, enabled, context_capacity, position`

func scanPoolMember(scan func(...any) error) (PoolMember, error) {
	var pm PoolMember
	var enabled int
	if err := scan(&pm.ModelID, &pm.Weight, &pm.Priority, &enabled, &pm.ContextCapacity, &pm.Position); err != nil {
		return pm, fmt.Errorf("scan pool member: %w", err)
	}
	pm.Enabled = enabled != 0
	return pm, nil
}

func (r *managedReads) poolMembers(ctx context.Context, id string) ([]PoolMember, error) {
	if r.bulk != nil {
		return append([]PoolMember{}, r.bulk.members[id]...), nil
	}
	members := []PoolMember{}
	if err := r.s.scanAll(ctx, func(scan func(...any) error) error {
		pm, err := scanPoolMember(scan)
		members = append(members, pm)
		return err
	}, `SELECT `+poolMemberColumns+`
		FROM managed_model_target WHERE managed_model_id = ? ORDER BY position ASC, model_id ASC`, id); err != nil {
		return nil, fmt.Errorf("load pool members: %w", err)
	}
	return members, nil
}

// model is ModelByID. Bulk answers are copies: callers keep and edit them.
func (r *managedReads) model(ctx context.Context, id string) (*Model, error) {
	if r.bulk == nil {
		return r.s.ModelByID(ctx, id)
	}
	m := r.bulk.models[id]
	if m == nil {
		return nil, ErrNotFound
	}
	c := *m
	c.Modalities = slices.Clone(m.Modalities)
	return &c, nil
}

// adapterType is the upstream's adapter, "" when it was deleted.
func (r *managedReads) adapterType(ctx context.Context, upstreamID string) string {
	if r.bulk != nil {
		return r.bulk.adapters[upstreamID]
	}
	up, err := r.s.UpstreamByID(ctx, upstreamID)
	if err != nil {
		return ""
	}
	return up.AdapterType
}

func (r *managedReads) routerConfig(ctx context.Context, id string) (string, RouterConfig, error) {
	if r.bulk == nil {
		return r.s.RouterConfigFor(ctx, id)
	}
	row, ok := r.bulk.routers[id]
	if !ok {
		return "", RouterConfig{}, ErrNotFound
	}
	return decodeRouterConfig(row[0], row[1])
}

// managed is a managed model's own row, unresolved; nil when there is none.
func (r *managedReads) managed(ctx context.Context, id string) (*ManagedModel, error) {
	if r.bulk != nil {
		m := r.bulk.managed[id]
		if m == nil {
			return nil, nil
		}
		c := *m
		return &c, nil
	}
	raw, err := scanManagedModel(r.s.queryRow(ctx, `SELECT `+managedModelColumns+` FROM managed_model WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load router default: %w", err)
	}
	return raw, nil
}
