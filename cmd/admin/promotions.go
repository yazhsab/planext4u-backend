package main

import (
	"context"
	"errors"
	"strings"

	"github.com/yazhsab/planext4u-backend/internal/promotions"
)

func promotionsEnabled(lookup func(string) (string, bool)) (bool, error) {
	v, _ := lookup("PROMOTIONS_ENABLED")
	switch strings.TrimSpace(v) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, errors.New("promotions enabled must be true or false")
	}
}
func promotionReady(ctx context.Context, enabled bool, s *promotions.Service) error {
	if !enabled {
		return s.LegacyReady(ctx)
	}
	return s.Ready(ctx)
}
