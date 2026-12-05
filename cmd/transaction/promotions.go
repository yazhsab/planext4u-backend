package main

import (
	"context"
	"errors"
	"strings"

	"github.com/yazhsab/planext4u-backend/internal/checkout"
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
func configurePromotionAuthority(ctx context.Context, enabled bool, s *promotions.Service, p *checkout.PostgresConfigurationProvider) (checkout.PromotionAuthority, error) {
	if !enabled {
		return nil, s.LegacyReady(ctx)
	}
	if e := s.ReaderReady(ctx); e != nil {
		return nil, e
	}
	p.UseGovernedPromotions()
	return s, nil
}
