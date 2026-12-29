package store

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// The account check and the write are one step: of many people storing the
// same vendor account at once, exactly one gets it while sharing is off, and
// all do while it is on. Runs on SQLite and, with
// JANUS_TEST_METADATA_POSTGRES, on PostgreSQL.
func TestSubscriptionAccountSharingIsAtomic(t *testing.T) {
	s := newMetadataTestStore(t)
	ctx := context.Background()
	connectAll := func(subject string) (ok, taken int) {
		errs := make([]error, 8)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = s.UpsertSubscription(ctx, SubscriptionUpsert{UserID: string(rune('a' + i)), Provider: "xai", AccountSubject: subject})
			}()
		}
		wg.Wait()
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrSubscriptionAccountTaken):
				taken++
			default:
				t.Fatal(err)
			}
		}
		return ok, taken
	}
	if ok, taken := connectAll("one"); ok != 1 || taken != 7 {
		t.Fatalf("sharing off: %d connected, %d refused", ok, taken)
	}
	if err := s.SetSubscriptionSharingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if ok, taken := connectAll("one"); ok != 8 || taken != 0 {
		t.Fatalf("sharing on: %d connected, %d refused", ok, taken)
	}
	if err := s.SetSubscriptionSharingEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if ok, taken := connectAll("one"); ok != 8 || taken != 0 {
		t.Fatalf("off again, reconnecting: %d connected, %d refused", ok, taken)
	}
}
