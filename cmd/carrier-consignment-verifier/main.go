package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/carrierruntime"
	"github.com/yazhsab/planext4u-backend/internal/platform/logging"
	"github.com/yazhsab/planext4u-backend/internal/platform/server"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, lookup func(string) (string, bool), output, diagnostic io.Writer) int {
	check := len(args) == 1 && args[0] == "check"
	if len(args) != 0 && !check {
		fmt.Fprintln(diagnostic, "usage: carrier-consignment-verifier [check]")
		return 2
	}
	cfg, err := loadConfig(lookup)
	if err != nil {
		fmt.Fprintln(diagnostic, "invalid consignment verifier settings")
		return 2
	}
	if !cfg.enabled {
		fmt.Fprintln(output, "carrier consignment verifier disabled")
		return 0
	}
	logger, err := logging.New(output, cfg.service.LogLevel)
	if err != nil {
		return 2
	}
	if err := serve(ctx, cfg, logger, check); err != nil {
		fmt.Fprintln(diagnostic, "consignment verifier authority or listener unavailable")
		return 1
	}
	if check {
		fmt.Fprintln(output, "carrier consignment verifier authority verified")
	}
	return 0
}

func serve(ctx context.Context, cfg runtimeConfig, logger *slog.Logger, check bool) error {
	keys, err := loadPublicKeys(cfg.keysFile)
	if err != nil {
		return err
	}
	dsn, err := carrierruntime.ReadPrivateFile(cfg.databaseFile, 4096)
	if err != nil {
		return err
	}
	settings, err := carrierruntime.DatabaseConfig(dsn, cfg.service.Environment, carrierruntime.DatabaseAuthority{
		Role: carrier.ConsignmentVerifierRole, Procedure: carrier.ConsignmentObservationProcedure, Application: "carrier-consignment-verifier",
	})
	clear(dsn)
	if err != nil {
		return err
	}
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(startup, settings)
	if err != nil {
		return err
	}
	defer pool.Close()
	verifier, err := carrier.NewConsignmentObservationService(carrier.ConsignmentEvidenceConfig{Enabled: true, Authorities: keys}, pool, time.Now)
	if err != nil {
		return err
	}
	if err := verifier.Ready(startup); err != nil {
		return err
	}
	if check {
		return nil
	}
	application := server.New(cfg.service, logger, version, server.WithReadiness(verifier.Ready),
		server.WithApplication(verifier.ObservationHandler(), func(*http.Request) string { return carrier.ConsignmentObservationRoute }))
	return application.Serve(ctx)
}
