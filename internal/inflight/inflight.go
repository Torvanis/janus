// Package inflight counts work that a shutdown has to wait for.
package inflight

import (
	"context"
	"sync"
)

// Group counts work in progress. Unlike a sync.WaitGroup it may be waited for
// while new work begins: a WaitGroup panics when it is added to between the
// moment its count reaches zero and the moment the waiter wakes up, and a
// shutdown cannot rule that out (a reply that is being saved, a classifier
// call that ends). The zero value is ready to use.
type Group struct {
	mu   sync.Mutex
	n    int
	idle chan struct{} // closed when n reaches zero; nil while nobody waits
}

// Add counts n more pieces of work, or fewer when n is negative.
func (g *Group) Add(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n += n
	if g.n < 0 {
		panic("inflight: more work ended than began")
	}
	if g.n == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

// Done ends one piece of work.
func (g *Group) Done() { g.Add(-1) }

// Wait blocks until there was a moment without work, or ctx ends.
func (g *Group) Wait(ctx context.Context) error {
	g.mu.Lock()
	if g.n == 0 {
		g.mu.Unlock()
		return nil
	}
	if g.idle == nil {
		g.idle = make(chan struct{})
	}
	idle := g.idle
	g.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
