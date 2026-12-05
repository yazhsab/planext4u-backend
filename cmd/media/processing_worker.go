package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/media"
)

func processMediaJobs(ctx context.Context, logger *slog.Logger, service *media.Service,
	repository *media.PostgresRepository, photos *media.S3DeliveryPhotoStorage, interval time.Duration) {
	run := func() {
		if photos != nil {
			expiry, cancel := context.WithTimeout(ctx, 3*time.Second)
			expired, err := repository.ExpireAbandonedDeliveryPhotoGrants(expiry, photos.Binding())
			cancel()
			if err != nil && ctx.Err() == nil {
				logger.Warn("delivery photo grant expiry pending")
			} else if expired > 0 {
				logger.Info("expired abandoned delivery photo grants", "count", expired)
			}
		}
		attempt, cancel := context.WithTimeout(ctx, 110*time.Second)
		defer cancel()
		completed, err := service.ProcessVisualJobs(attempt, 1)
		if err != nil && ctx.Err() == nil {
			logger.Warn("private media processing pending", "completed", completed)
		} else if completed > 0 {
			logger.Info("completed private media processing", "count", completed)
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
