package httpapi

import (
	"context"
	"slices"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// While the tools of a reply are chosen the models are read once, per person;
// everything else, the reply's own requests included, reads them afresh.
func TestChatLookups(t *testing.T) {
	h, _ := chatHarness(t)
	addImageModel(t, h, "test-image")
	other := &store.User{ID: "someone-else"}
	ctx := context.Background()
	once := withLookups(ctx)
	has := func(ctx context.Context, u *store.User) (picture, catalog bool) {
		c, err := h.server.grantedCatalog(ctx, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(h.server.chatImageModels(ctx, u), "test-image"),
			slices.ContainsFunc(c.Models, func(m *store.Model) bool { return m.PublicName() == "test-image" })
	}
	if p, c := has(once, h.user); !p || !c {
		t.Fatalf("before: %v %v", p, c)
	}
	names := h.server.chatImageModels(once, h.user)
	names[0] = "changed by a caller"
	if _, err := h.store.DB().ExecContext(ctx, "UPDATE model SET status='disabled' WHERE name='test-image'"); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	if p, c := has(once, h.user); !p || !c {
		t.Errorf("read again while choosing: %v %v", p, c)
	}
	if p, c := has(ctx, h.user); p || c {
		t.Errorf("a new request still sees the model: %v %v", p, c)
	}
	if p, c := has(once, other); p || c {
		t.Errorf("another person got this person's models: %v %v", p, c)
	}
}
