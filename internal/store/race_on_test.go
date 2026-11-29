//go:build race

package store

// raceEnabled: the report equivalence matrices are pure single-goroutine
// query comparisons that take 7+ minutes under -race, so they skip there.
// The FIPS CI job (no -race) still runs every combination.
const raceEnabled = true
