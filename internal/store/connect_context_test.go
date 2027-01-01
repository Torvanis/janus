package store

import (
	"context"
	"testing"
)

// A new SQLite file on a slow disk is slow, not unreachable: only a database
// server gets a time limit for the first connection.
func TestOnlyADatabaseServerHasAConnectLimit(t *testing.T) {
	for dialect, want := range map[Dialect]bool{DialectSQLite: false, DialectPostgres: true} {
		ctx, cancel := connectContext(context.Background(), dialect)
		if _, got := ctx.Deadline(); got != want {
			t.Errorf("%s: has a limit = %v, want %v", dialect, got, want)
		}
		cancel()
	}
}
