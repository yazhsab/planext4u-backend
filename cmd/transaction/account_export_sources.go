package main

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/accountexportsources"
	"github.com/yazhsab/planext4u-backend/internal/emergency"
	"github.com/yazhsab/planext4u-backend/internal/localverticals"
)

func configureAccountExportSources(pool *pgxpool.Pool, lookup func(string) (string, bool), local *localverticals.PostgresService, emergencyService *emergency.PostgresService) (*accountexportsources.Runtime, error) {
	return accountexportsources.Configure(pool, accountexportsources.Options{
		Group: "transaction",
		Transforms: map[string]accountexportsources.Transform{
			"transaction.classified_listings": local.ExportClassifiedContacts,
			"transaction.emergency_requests":  emergencyService.ExportRequestLocations,
			"transaction.emergency_messages":  emergencyService.ExportMessages,
		},
		TransformReady: map[string]func(context.Context) error{
			"transaction.classified_listings": local.AccountExportReady,
			"transaction.emergency_requests":  emergencyService.AccountExportReady,
			"transaction.emergency_messages":  emergencyService.AccountExportReady,
		},
	}, lookup)
}
