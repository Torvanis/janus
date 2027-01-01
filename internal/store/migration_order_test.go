package store

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// schemaOf is every table with its columns, in no particular order of either:
// an upgrade adds columns at the end, a fresh install where they stand.
func schemaOf(t *testing.T, s *Store) map[string][]string {
	t.Helper()
	q := `SELECT m.name, p.name FROM sqlite_master m, pragma_table_info(m.name) p WHERE m.type = 'table'`
	if s.dialect == DialectPostgres {
		q = `SELECT table_name, column_name || ' ' || data_type FROM information_schema.columns WHERE table_schema = current_schema()`
	}
	return pairs(t, s, q)
}

func indexesOf(t *testing.T, s *Store) map[string][]string {
	t.Helper()
	q := `SELECT tbl_name, name FROM sqlite_master WHERE type = 'index' AND name NOT LIKE 'sqlite_%'`
	if s.dialect == DialectPostgres {
		q = `SELECT tablename, indexname FROM pg_indexes WHERE schemaname = current_schema()`
	}
	return pairs(t, s, q)
}

func pairs(t *testing.T, s *Store, q string) map[string][]string {
	t.Helper()
	rows, err := s.db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var table, name string
		if err := rows.Scan(&table, &name); err != nil {
			t.Fatal(err)
		}
		out[table] = append(out[table], name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, names := range out {
		slices.Sort(names)
	}
	return out
}

// asFirstWritten are migrations as development databases ran them, before
// parts of them became migrations of their own (splitMigrations).
var asFirstWritten = map[string]migration{
	"0115_voice_steps": {name: "0115_voice_steps", stmt: []string{
		`ALTER TABLE usage_event ADD COLUMN voice_call_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_usage_voice_call ON usage_event (voice_call_id)`,
		`ALTER TABLE chat_user_setting ADD COLUMN voice_pause TEXT NOT NULL DEFAULT ''`,
	}},
	"0118_classifier_cost": {name: "0118_classifier_cost", stmt: []string{
		`ALTER TABLE usage_event ADD COLUMN run_model_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE usage_event ADD COLUMN run_model_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE usage_rollup ADD COLUMN run_count BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE usage_rollup ADD COLUMN run_cost_nanousd BIGINT NOT NULL DEFAULT 0`,
		`UPDATE usage_rollup SET run_count = request_count, run_cost_nanousd = cost_nanousd, request_count = 0, error_count = 0
			WHERE user_id = '' AND service_token_id = '' AND token_id = ''`,
	}},
}

// Migrations were written side by side, and databases exist that have some of
// the later ones and not the earlier. Whatever a database has, it ends with
// the schema of a fresh install, and what was in it is still there.
func TestMigrationsFromEveryStartingPoint(t *testing.T) {
	ctx := context.Background()
	all := migrations
	defer func() { migrations = all }()
	fresh := newRollupStore(t)
	if _, err := fresh.BuildIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	wantTables, wantIndexes := schemaOf(t, fresh), indexesOf(t, fresh)
	for name, want := range map[string]bool{"idx_usage_user_time_app": true, "idx_usage_in_voice_call": true, "idx_usage_user_time": false, "idx_usage_voice_call": false} {
		if slices.Contains(wantIndexes["usage_event"], name) != want {
			t.Errorf("index %s: there is %v, want %v", name, !want, want)
		}
	}

	const last = "0108_chat_user_prefs" // of 2026.12.2 and 2026.12.3
	voice := []string{"0109_voice_session", "0110_chat_voice", "0115_voice_steps"}
	review := []string{"0111_usage_count_index", "0112_totp_last_step", "0117_usage_refused", "0118_classifier_cost"}
	for _, c := range []struct {
		name string
		has  []string
	}{
		{"2026.12.2", nil},
		{"with the voice migrations", voice},
		{"with the first voice migrations", voice[:2]},
		{"with the review migrations", review},
		{"a development database at 0130", append(append(slices.Clone(voice), review...), "0119_voice_session_chat", "0120_failed_check", "0130_chat_provider_search")},
	} {
		t.Run(c.name, func(t *testing.T) {
			at := slices.IndexFunc(all, func(m migration) bool { return m.name == last })
			if at < 0 {
				t.Fatal(last + " is gone")
			}
			migrations = slices.Clone(all[:at+1])
			for _, m := range all[at+1:] {
				if slices.Contains(c.has, m.name) {
					if first, ok := asFirstWritten[m.name]; ok {
						m = first
					}
					migrations = append(migrations, m)
				}
			}
			s := newRollupStore(t)
			hour := FormatTime(time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour))
			// Two classifier runs in the hourly sums, one of which failed:
			// requests until 0118 has run, runs from then on.
			runs := `INSERT INTO usage_rollup (bucket, model_name, http_status, request_count, error_count, cost_nanousd) VALUES ('` + hour + `', 'guard', 502, 2, 1, 7)`
			if slices.Contains(c.has, "0118_classifier_cost") {
				runs = `INSERT INTO usage_rollup (bucket, model_name, http_status, run_count, cost_nanousd, run_cost_nanousd) VALUES ('` + hour + `', 'guard', 502, 2, 7, 7)`
			}
			for _, q := range []string{
				runs,
				`INSERT INTO usage_event (id, created_at, user_id, model_name, http_status, cost_nanousd) VALUES ('before', '` + hour + `', 'u1', 'm', 200, 42)`,
				`INSERT INTO usage_rollup (bucket, user_id, model_name, http_status, request_count, cost_nanousd) VALUES ('` + hour + `', 'u1', 'm', 200, 1, 42)`,
				`INSERT INTO chat_user_setting (user_id, updated_at) VALUES ('u1', '` + hour + `')`,
			} {
				if _, err := s.db.ExecContext(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			migrations = all
			for range 2 { // the second replica finds nothing left to do
				if err := s.Migrate(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.BuildIndexes(ctx); err != nil {
				t.Fatal(err)
			}
			if got := schemaOf(t, s); !reflect.DeepEqual(got, wantTables) {
				for table := range wantTables {
					if !slices.Equal(got[table], wantTables[table]) {
						t.Errorf("%s: %v, a fresh install has %v", table, got[table], wantTables[table])
					}
				}
			}
			if got := indexesOf(t, s); !reflect.DeepEqual(got, wantIndexes) {
				t.Errorf("indexes %v, a fresh install has %v", got, wantIndexes)
			}
			var applied int
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migration`).Scan(&applied); err != nil || applied != len(all) {
				t.Errorf("%d migrations recorded, want %d (%v)", applied, len(all), err)
			}
			old, err := s.UsageEventByID(ctx, "before")
			if err != nil || old.CostNano != 42 || old.Refused || old.VoiceCallID != "" || old.RunModelID != "" {
				t.Errorf("the event of before: %+v, %v", old, err)
			}
			var sums [5]int
			if err := s.queryRow(ctx, `SELECT request_count, error_count, run_count, cost_nanousd, run_cost_nanousd FROM usage_rollup WHERE model_name = 'guard'`).
				Scan(&sums[0], &sums[1], &sums[2], &sums[3], &sums[4]); err != nil || sums != [5]int{0, 0, 2, 7, 7} {
				t.Errorf("hourly sums of classifier runs (requests, errors, runs, cost, cost of runs): %v, %v", sums, err)
			}
			// Every new column at once, each with a value of its own: one that
			// changed places with another shows.
			e := &UsageEvent{UserID: "u1", ModelName: "m", HTTPStatus: 200, ChatMessageID: "msg", ChatSubcall: true, VoiceCallID: "call",
				BilledUnit: "unit", BilledLine: "line", MediaKind: "kind", Refused: true, RunModelID: "run", RunModelName: "runner"}
			if err := s.InsertUsageEvent(ctx, e); err != nil {
				t.Fatal(err)
			}
			got, err := s.UsageEventByID(ctx, e.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range []struct{ got, want any }{{got.ChatMessageID, "msg"}, {got.ChatSubcall, true}, {got.VoiceCallID, "call"}, {got.BilledUnit, "unit"},
				{got.BilledLine, "line"}, {got.MediaKind, "kind"}, {got.Refused, true}, {got.RunModelID, "run"}, {got.RunModelName, "runner"}} {
				if f.got != f.want {
					t.Errorf("read back %v, wrote %v", f.got, f.want)
				}
			}
		})
	}
}

// Numbers say in which order migrations were made and are never given twice.
func TestMigrationNumbersAreUsedOnce(t *testing.T) {
	seen, before := map[string]string{}, ""
	for _, m := range migrations {
		number, _, _ := strings.Cut(m.name, "_")
		if number < "0109" {
			continue
		}
		if other := seen[number]; other != "" {
			t.Errorf("%s and %s have the same number", other, m.name)
		}
		if seen[number] = m.name; number < before {
			t.Errorf("%s stands after %s", m.name, fmt.Sprintf("a migration with number %s", before))
		}
		before = number
	}
}
