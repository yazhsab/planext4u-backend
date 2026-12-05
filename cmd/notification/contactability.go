package main

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/notification"
)

// OFF preserves the215 schema/runtime. ON requires the216 identity18 authority.
func configureNotificationContactability(ctx context.Context, base *pgxpool.Config, s *notification.Service, lookup func(string) (string, bool)) (func(context.Context) error, func(), error) {
	enabled, err := notificationContactabilityEnabled(requiredValue(lookup, "NOTIFICATION_CONTACTABILITY_ENABLED"))
	if err != nil || base == nil || s == nil {
		return nil, nil, errors.New("invalid notification contactability configuration")
	}
	return notification.ConfigurePostgresContactability(ctx, base, s, enabled)
}

func notificationContactabilityEnabled(raw string) (bool, error) {
	switch raw {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, errors.New("invalid notification contactability flag")
	}
}
