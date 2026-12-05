package main

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/media"
)

func privateMediaErasureDrain(lookup func(string) (string, bool)) (time.Duration, error) {
	enabled, _ := lookup("MEDIA_PRIVATE_ERASURE_WORKER_ENABLED")
	seconds, _ := lookup("MEDIA_PRIVATE_ERASURE_UPLOAD_DRAIN_SECONDS")
	if enabled == "" || enabled == "false" {
		if seconds != "" {
			return 0, fmt.Errorf("private media erasure drain requires an enabled worker")
		}
		return 0, nil
	}
	drain, err := strconv.Atoi(seconds)
	if enabled != "true" || err != nil || drain < 1 || drain > 86400 || strconv.Itoa(drain) != seconds {
		return 0, fmt.Errorf("private media erasure requires an explicit upload drain of 1 to 86400 whole seconds")
	}
	return time.Duration(drain) * time.Second, nil
}

func readyIdentityDocumentErasureEnabled(lookup func(string) (string, bool), workerEnabled bool) (bool, error) {
	switch value, _ := lookup("MEDIA_PRIVATE_ERASURE_INCLUDE_READY_IDENTITY_DOCUMENTS"); value {
	case "", "false":
		return false, nil
	case "true":
		if workerEnabled {
			return true, nil
		}
	}
	return false, fmt.Errorf("ready identity document erasure requires an enabled private media worker and an explicit boolean")
}

func processPrivateMediaErasure(ctx context.Context, logger *slog.Logger, worker *media.PrivateMediaErasureWorker, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := worker.RunOnce(ctx); err != nil && ctx.Err() == nil {
				logger.Warn("private media erasure attempt unavailable")
			}
		}
	}
}
