package jobs

import (
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// Every violation kind the gateway writes has a retention bound: a kind
// missing here is kept forever.
func TestEveryViolationKindHasARetention(t *testing.T) {
	kinds := store.SecgwCheckKinds()
	if len(kinds) < 8 {
		t.Fatalf("only %d check kinds", len(kinds))
	}
	for _, k := range kinds {
		r, ok := store.SecgwRetentions[k]
		if !ok || r.MaxAgeHours <= 0 || r.MaxCount <= 0 {
			t.Errorf("%s: no retention bound (%+v)", k, r)
		}
	}
}
