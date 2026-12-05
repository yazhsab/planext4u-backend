package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
var errUnavailable = errors.New("carrier callback ingress authority unavailable")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, lookup func(string) (string, bool), output, diagnostic io.Writer) int {
	check := len(args) == 1 && args[0] == "check"
	if len(args) != 0 && !check {
		fmt.Fprintln(diagnostic, "usage: carrier-callback [check]")
		return 2
	}
	cfg, err := loadConfig(lookup)
	if err != nil {
		fmt.Fprintln(diagnostic, "invalid carrier callback ingress settings")
		return 2
	}
	if !cfg.enabled {
		fmt.Fprintln(output, "carrier callback ingress disabled")
		return 0
	}
	logger, err := logging.New(output, cfg.service.LogLevel)
	if err != nil {
		return 2
	}
	if err := serve(ctx, cfg, logger, check); err != nil {
		fmt.Fprintln(diagnostic, "carrier callback ingress authority or listener unavailable")
		return 1
	}
	if check {
		fmt.Fprintln(output, "carrier callback ingress authority verified")
	}
	return 0
}

func serve(ctx context.Context, cfg runtimeConfig, logger *slog.Logger, check bool) error {
	accounts, err := loadAccounts(cfg.accountsFile)
	if err != nil {
		return errUnavailable
	}
	defer func() {
		for _, account := range accounts {
			clear(account.SigningKey)
		}
	}()
	dsn, err := carrierruntime.ReadPrivateFile(cfg.databaseFile, 4096)
	if err != nil {
		return errUnavailable
	}
	settings, err := databaseConfig(dsn, cfg.service.Environment)
	clear(dsn)
	if err != nil {
		return errUnavailable
	}

	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(startup, settings)
	if err != nil {
		return errUnavailable
	}
	defer pool.Close()
	attester, err := carrier.NewDeliveryAttester(carrier.Config{Enabled: true, Authorities: accounts}, pool, time.Now)
	if err != nil || attester.IngressReady(startup) != nil {
		return errUnavailable
	}
	if check {
		return nil
	}
	service := server.New(cfg.service, logger, version, server.WithReadiness(attester.IngressReady),
		server.WithApplication(attester.CallbackHandler(), nil))
	return service.Serve(ctx)
}
