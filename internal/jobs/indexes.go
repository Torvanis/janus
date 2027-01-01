package jobs

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// indexBuildRetry is the wait before trying again after a failed build.
const indexBuildRetry = 10 * time.Minute

// StartIndexBuilds builds the large indexes this database still lacks
// (store.BuildIndexes) while the gateway serves, retrying until none is
// missing.
func StartIndexBuilds(ctx context.Context, wg *sync.WaitGroup, s *store.Store, logger *slog.Logger) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			started := time.Now()
			built, err := s.BuildIndexes(ctx)
			if built > 0 {
				logger.InfoContext(ctx, "database indexes built", "indexes", built, "duration_ms", time.Since(started).Milliseconds())
			}
			if err == nil || ctx.Err() != nil {
				return
			}
			logger.WarnContext(ctx, "building database indexes failed; pages stay slower until it succeeds", "error", err.Error(), "retry_in", indexBuildRetry.String())
			select {
			case <-ctx.Done():
				return
			case <-time.After(indexBuildRetry):
			}
		}
	}()
}
