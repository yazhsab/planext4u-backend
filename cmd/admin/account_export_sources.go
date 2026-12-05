package main

import (
	"context"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/accountexportsources"
)

func configureAccountExportSources(ctx context.Context, pool *pgxpool.Pool, lookup func(string) (string, bool)) (*accountexportsources.Runtime, error) {
	runtime, err := accountexportsources.Configure(pool, accountexportsources.Options{Group: "administration"}, lookup)
	if err != nil {
		return nil, err
	}
	if err = runtime.Ready(ctx); err != nil {
		return nil, err
	}
	return runtime, nil
}
