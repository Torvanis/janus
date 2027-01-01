package httpapi

import (
	"context"
	"sync"

	"github.com/torvanis/janus/internal/store"
)

// chatLookups keeps what a person may use for as long as the tools of one
// reply are being chosen. Pictures, editing them, video and music each ask for
// the same list of models, and on an instance with many models reading it for
// each of them held every answer up by most of a second.
type chatLookups struct {
	mu       sync.Mutex
	catalogs map[string]GrantedCatalog // by user id
	images   map[string][]string
	offers   map[string][]chatOffer // by user id
	down     map[string]bool        // models that do not respond (modelsDown)
	search   *bool                  // whether the search service answers
}

type chatLookupsKey struct{}

// withLookups is for the choice of tools only. The run itself must not get
// this context: what it may use is decided again on every request.
func withLookups(ctx context.Context) context.Context {
	return context.WithValue(store.WithEnabledModels(ctx), chatLookupsKey{}, &chatLookups{catalogs: map[string]GrantedCatalog{}, images: map[string][]string{}, offers: map[string][]chatOffer{}})
}

func lookupsFrom(ctx context.Context) *chatLookups {
	l, _ := ctx.Value(chatLookupsKey{}).(*chatLookups)
	return l
}
