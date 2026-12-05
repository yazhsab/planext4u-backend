package main

import (
	"context"
	"log/slog"
	"time"
)

type audienceWorker interface {
	RunOnce(context.Context) (bool, error)
}

// Each tick is bounded so one slow source query cannot prevent shutdown or
// monopolize the administrator pool. RunOnce owns durable due-time and claims.
func audienceRefreshLoop(ctx context.Context, logger *slog.Logger, worker audienceWorker) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		for attempt := 0; attempt < 10; attempt++ {
			run, cancel := context.WithTimeout(ctx, 20*time.Second)
			worked, err := worker.RunOnce(run)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					logger.Warn("audience membership refresh pending")
				}
				break
			}
			if !worked {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
