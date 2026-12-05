package main

import (
	"context"
	"fmt"
	"net/http"

	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
)

func configureErasureAssessment(ctx context.Context, config runtimeConfig, repository *identity.PostgresRepository, lookup func(string) (string, bool)) (http.Handler, error) {
	enabled, _ := lookup("IDENTITY_ERASURE_ASSESSMENT_ENABLED")
	switch enabled {
	case "", "false":
		return nil, nil
	case "true":
	default:
		return nil, fmt.Errorf("IDENTITY_ERASURE_ASSESSMENT_ENABLED must be true or false")
	}
	keyFile, _ := lookup("IDENTITY_ERASURE_ASSESSMENT_HMAC_KEY_FILE")
	key, err := sessionauthority.ReadKey(keyFile)
	if err != nil {
		return nil, fmt.Errorf("load dedicated identity erasure assessment key: %w", err)
	}
	assessment, err := identity.NewErasureAssessment(repository, config.tenantID, config.allowedCountries)
	if err != nil {
		return nil, err
	}
	if err = assessment.Ready(ctx); err != nil {
		return nil, err
	}
	return erasureassessment.NewServer(assessment, key)
}
