//go:build race

package jobs

// raceEnabled: the planner executor's data fixture runs the pure-Go SQLite
// engine, which is ~35x slower under -race; race runs use a smaller
// fixture and skip the pure result comparisons (the non-race job runs them).
const raceEnabled = true
