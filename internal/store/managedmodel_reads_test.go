package store

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// Listing managed models answers exactly what loading each one does, with a
// number of statements that does not grow with the list.
func TestListManagedModelsMatchesSingleReadsAtAFixedCost(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		up, err := s.CreateUpstream(ctx, "live", "openai_compatible", "https://live.example.com", "", "")
		if err != nil {
			t.Fatal(err)
		}
		gone, err := s.CreateUpstream(ctx, "gone", "gemini", "https://gone.example.com", "", "")
		if err != nil {
			t.Fatal(err)
		}
		a, b, c := seedEnabledModel(t, s, up.ID, "model-a"), seedEnabledModel(t, s, up.ID, "model-b"), seedEnabledModel(t, s, gone.ID, "model-c")
		must := func(m *ManagedModel, err error) *ManagedModel {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			return m
		}
		fallback := must(s.CreateManagedModel(ctx, "with-fallback", "", a.ID, "admin"))
		if err := s.exec(ctx, `UPDATE managed_model SET fallback_model_id=?, fallback_triggers='["target_unavailable"]' WHERE id=?`, b.ID, fallback.ID); err != nil {
			t.Fatal(err)
		}
		onGone := must(s.CreateManagedModel(ctx, "on-gone", "", c.ID, "admin"))
		pool := must(s.CreateManagedModel(ctx, "pool", "", a.ID, "admin"))
		for i, id := range []string{b.ID, c.ID, "no-such-model"} {
			if err := s.exec(ctx, `INSERT INTO managed_model_target(managed_model_id, model_id, weight, priority, enabled, context_capacity, position, created_at) VALUES(?,?,1,?,1,0,?,'')`, pool.ID, id, i, i+1); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.exec(ctx, `UPDATE managed_model SET target_model_id='no-such-model' WHERE id=?`, must(s.CreateManagedModel(ctx, "broken", "", b.ID, "admin")).ID); err != nil {
			t.Fatal(err)
		}
		disabled := must(s.CreateManagedModel(ctx, "off", "", b.ID, "admin"))
		if err := s.exec(ctx, `UPDATE managed_model SET status='disabled' WHERE id=?`, disabled.ID); err != nil {
			t.Fatal(err)
		}
		router := func(name, target, def string) {
			t.Helper()
			m := must(s.CreateManagedModel(ctx, name, "", target, "admin"))
			if err := s.exec(ctx, `UPDATE managed_model SET kind=? WHERE id=?`, ManagedKindRouter, m.ID); err != nil {
				t.Fatal(err)
			}
			if def != "" {
				if err := s.exec(ctx, `INSERT INTO routing_router(managed_model_id, mode, config, updated_at) VALUES(?,?,?,?)`, m.ID, RouterModeShadow, `{"default":{"model_id":"`+def+`"}}`, FormatTime(nowUTC())); err != nil {
					t.Fatal(err)
				}
			}
		}
		router("r-pool", a.ID, pool.ID)
		router("r-off", a.ID, disabled.ID)
		router("r-plain", a.ID, b.ID)
		router("r-fallback", a.ID, fallback.ID)
		router("r-no-config", a.ID, "")
		router("r-missing", a.ID, "no-such-model")
		if err := s.exec(ctx, `INSERT INTO model_grant(id, model_id, grantee_type, grantee_id, created_at, model_kind) VALUES('g1',?,'all_users','','',?)`, pool.ID, ModelKindManaged); err != nil {
			t.Fatal(err)
		}
		if err := s.SetModelStatus(ctx, a.ID, ModelDisabled); err != nil {
			t.Fatal(err)
		}
		if err := s.SoftDeleteUpstream(ctx, gone.ID); err != nil {
			t.Fatal(err)
		}

		list := func(f ManagedModelFilter) (out []*ManagedModel, queries int64) {
			queries = s.CountStatements(func() {
				if out, err = s.ListManagedModels(ctx, f); err != nil {
					t.Fatal(err)
				}
			})
			return out, queries
		}
		all, few := list(ManagedModelFilter{})
		if len(all) != 11 {
			t.Fatalf("%d managed models", len(all))
		}
		only, _ := list(ManagedModelFilter{Kind: ManagedKindRouter})
		if len(only) != 6 {
			t.Fatalf("%d routers", len(only))
		}
		for _, got := range append(all, only...) {
			one := must(s.ManagedModelByID(ctx, got.ID))
			x, _ := json.Marshal(got)
			y, _ := json.Marshal(one)
			if string(x) != string(y) {
				t.Errorf("%s\n listed %s\n loaded %s", got.Name, x, y)
			}
		}
		_ = onGone
		for i := range 20 {
			must(s.CreateManagedModel(ctx, fmt.Sprintf("more-%d", i), "", b.ID, "admin"))
		}
		if _, many := list(ManagedModelFilter{}); many != few {
			t.Errorf("11 managed models took %d statements, 31 took %d", few, many)
		}
	})
}

func TestListUpstreamsCountsModelsInOneRead(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		want := map[string]int{}
		for i := range 5 {
			up, err := s.CreateUpstream(ctx, fmt.Sprintf("up-%d", i), "openai_compatible", "https://api.example.com", "", "")
			if err != nil {
				t.Fatal(err)
			}
			for j := range i {
				if _, err := s.UpsertDiscoveredModel(ctx, up.ID, fmt.Sprintf("m-%d", j), []string{"chat"}); err != nil {
					t.Fatal(err)
				}
			}
			want[up.ID] = i
		}
		var ups []*Upstream
		n := s.CountStatements(func() {
			var err error
			if ups, err = s.ListUpstreams(ctx); err != nil {
				t.Fatal(err)
			}
		})
		if len(ups) != 5 || n > 2 {
			t.Errorf("%d upstreams in %d statements", len(ups), n)
		}
		for _, u := range ups {
			if u.ModelCount != want[u.ID] {
				t.Errorf("%s has %d models, want %d", u.Name, u.ModelCount, want[u.ID])
			}
		}
	})
}

// The access matrix names every model and grantee with a number of reads that
// does not grow with the grants; what is gone shows its id.
func TestListGrantsNamesEverythingAtAFixedCost(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		up, err := s.CreateUpstream(ctx, "prov", "openai_compatible", "https://api.example.com", "", "")
		if err != nil {
			t.Fatal(err)
		}
		m := seedEnabledModel(t, s, up.ID, "model-a")
		mm, err := s.CreateManagedModel(ctx, "alias", "", m.ID, "admin")
		if err != nil {
			t.Fatal(err)
		}
		named, _, err := s.UpsertUserFromIdentity(ctx, "a", "a@example.test", "Ann", false, false)
		if err != nil {
			t.Fatal(err)
		}
		unnamed, _, err := s.UpsertUserFromIdentity(ctx, "b", "b@example.test", "", false, false)
		if err != nil {
			t.Fatal(err)
		}
		team, err := s.CreateTeam(ctx, "Team", named.ID)
		if err != nil {
			t.Fatal(err)
		}
		group, err := s.CreateGroup(ctx, "Group")
		if err != nil {
			t.Fatal(err)
		}
		svc, _, err := s.CreateServiceToken(ctx, "Service", "", "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{}
		grant := func(modelID, kind, granteeType, granteeID, label string) {
			t.Helper()
			id := NewID()
			if err := s.exec(ctx, `INSERT INTO model_grant(id, model_id, grantee_type, grantee_id, created_at, model_kind) VALUES(?,?,?,?,'',?)`, id, modelID, granteeType, granteeID, kind); err != nil {
				t.Fatal(err)
			}
			want[id] = label
		}
		grant(m.ID, "model", GranteeAllUsers, "", "model-a prov All authenticated users")
		grant(m.ID, "model", GranteeUser, named.ID, "model-a prov Ann")
		grant(m.ID, "model", GranteeUser, "gone", "model-a prov gone")
		grant("no-model", "model", GranteeGroup, group.ID, "no-model  Group")
		grant(mm.ID, ModelKindManaged, GranteeUser, unnamed.ID, "alias  b@example.test")
		grant(mm.ID, ModelKindManaged, GranteeTeam, team.ID, "alias  Team")
		grant(mm.ID, ModelKindManaged, GranteeServiceToken, svc.ID, "alias  Service")
		grant(mm.ID, ModelKindManaged, GranteeAllServiceTokens, "", "alias  Every service token")
		grant("no-alias", ModelKindManaged, GranteeAllTeams, "", "no-alias  All teams (including future teams)")
		var grants []*Grant
		n := s.CountStatements(func() {
			if grants, err = s.ListGrants(ctx, ""); err != nil {
				t.Fatal(err)
			}
		})
		if len(grants) != len(want) || n > 8 {
			t.Errorf("%d grants, want %d, in %d statements", len(grants), len(want), n)
		}
		for _, g := range grants {
			if got := g.ModelName + " " + g.UpstreamName + " " + g.GranteeName; got != want[g.ID] {
				t.Errorf("%q, want %q", got, want[g.ID])
			}
		}
	})
}
