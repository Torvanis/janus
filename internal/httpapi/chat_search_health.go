package httpapi

import (
	"context"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// Whether the web search service of Chat answers, by the rule for upstreams:
// after store.NotRespondingAfter failures in a row, counted for all replicas,
// it is not offered any more, and one success brings it back.
//
// People's own searches are what is counted. While they fail, Janus tries a
// search of its own every minute, or nobody would find out that the service is
// back. Only a SearXNG is also tried while all is well: it costs nothing, and
// the others bill every search.

const (
	chatSearchRetryEvery = time.Minute
	chatSearchCheckEvery = 5 * time.Minute
)

// chatSearchReady reports whether Janus can search the web for a chat model.
func (s *Server) chatSearchReady(ctx context.Context) bool {
	return s.chatAdmin(ctx).Search.Ready() && s.chatSearchAnswers(ctx)
}

func (s *Server) chatSearchAnswers(ctx context.Context) bool {
	read := func() bool {
		n, err := s.Store.FailedChecks(ctx, store.ChatSearchCheck)
		if err != nil {
			s.Logger.WarnContext(ctx, "read whether web search answers", "error", err.Error())
		}
		return n < store.NotRespondingAfter
	}
	l := lookupsFrom(ctx)
	if l == nil {
		return read()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.search == nil {
		answers := read()
		l.search = &answers
	}
	return *l.search
}

func (s *Server) noteChatSearch(ctx context.Context, failed error) {
	var err error
	if failed == nil {
		_, err = s.Store.ClearFailedChecks(ctx, store.ChatSearchCheck)
	} else {
		// A name of its own for every failure: those of one reply come
		// within seconds of each other and are one failure.
		_, err = s.Store.CountFailedCheck(ctx, store.ChatSearchCheck, store.NewID(), failed.Error())
	}
	if err != nil {
		s.Logger.WarnContext(ctx, "note whether web search answers", "error", err.Error())
	}
}

// chatCheckSearch tries the search service when it is due. One replica does it
// for all.
func (s *Server) chatCheckSearch(ctx context.Context, up time.Duration) {
	cfg := s.chatAdmin(ctx).Search
	if !cfg.Ready() {
		return
	}
	failures, err := s.Store.FailedChecks(ctx, store.ChatSearchCheck)
	if err != nil {
		return // the database is away: nothing to learn now
	}
	name, every := "chat_search_retry", chatSearchRetryEvery
	if failures == 0 {
		if cfg.Provider != store.SearchProviderSearXNG || up < chatSearchCheckEvery {
			return
		}
		name, every = "chat_search_check", chatSearchCheckEvery
	}
	if mine, err := s.Store.ClaimAlert(ctx, name, every); err != nil || !mine {
		return
	}
	if _, err := s.chatSearch(ctx, cfg, "news"); err != nil {
		s.Logger.WarnContext(ctx, "chat web search does not answer", "provider", cfg.Provider, "error", err.Error())
	} else if failures > 0 {
		s.Logger.InfoContext(ctx, "chat web search answers again", "provider", cfg.Provider)
	}
}
