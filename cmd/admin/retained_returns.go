package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/franchise"
)

type retainedReturnsConfig struct {
	enabled  bool
	interval time.Duration
}

func loadRetainedReturnsConfig(lookup func(string) (string, bool)) (retainedReturnsConfig, error) {
	c := retainedReturnsConfig{interval: 30 * time.Second}
	if value, ok := lookup("FRANCHISE_RETAINED_RETURNS_ENABLED"); ok && strings.TrimSpace(value) != "" {
		switch strings.TrimSpace(value) {
		case "true":
			c.enabled = true
		case "false":
		default:
			return c, errors.New("retained return accounting enabled must be true or false")
		}
	}
	if value, ok := lookup("FRANCHISE_RETAINED_RETURNS_POLL_INTERVAL"); ok && strings.TrimSpace(value) != "" {
		v, e := time.ParseDuration(strings.TrimSpace(value))
		if e != nil || v < time.Second || v > 5*time.Minute {
			return c, errors.New("retained return accounting interval is outside limits")
		}
		c.interval = v
	}
	return c, nil
}

func (c retainedReturnsConfig) ready(ctx context.Context, s *franchise.Service) error {
	if !c.enabled {
		return nil
	}
	return s.RetainedReturnsReady(ctx)
}

type retainedReturnProcessor interface {
	ProcessRetainedReturns(context.Context, int) (int, error)
}

func retainedReturnsLoop(ctx context.Context, logger *slog.Logger, s retainedReturnProcessor, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		operation, cancel := context.WithTimeout(ctx, 45*time.Second)
		_, err := s.ProcessRetainedReturns(operation, 20)
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.Warn("retained return accounting will retry; accepted cash records remain unchanged")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
