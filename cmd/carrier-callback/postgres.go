package main

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/carrierruntime"
	platformconfig "github.com/yazhsab/planext4u-backend/internal/platform/config"
)

func databaseConfig(dsn []byte, environment platformconfig.Environment) (*pgxpool.Config, error) {
	return carrierruntime.DatabaseConfig(dsn, environment, carrierruntime.DatabaseAuthority{
		Role: carrier.CallbackRole, Procedure: carrier.CallbackProcedure, Application: "carrier-callback",
	})
}
