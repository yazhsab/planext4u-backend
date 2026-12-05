//go:build linux || darwin

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

const usage = "usage: media-bound-signature-erasure check|run"

type startupDependencies struct {
	openDB     func(context.Context, config, []byte) (*pgxpool.Pool, error)
	checkOwner func(context.Context, *pgxpool.Pool, *startupState) error
	openPurger func(context.Context, *startupState, []byte) (media.BoundSignatureVersionPurger, error)
}

var production = startupDependencies{openDB: openWorkerDatabase, checkOwner: checkOwner, openPurger: openPurger}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr, production)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, output, diagnostic io.Writer, deps startupDependencies) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		fmt.Fprintln(output, usage)
		return 0
	}
	if len(args) != 1 || (args[0] != "check" && args[0] != "run") {
		fmt.Fprintln(diagnostic, usage)
		return 2
	}
	cfg, err := loadConfig(getenv)
	if err != nil {
		fmt.Fprintln(diagnostic, "invalid bound signature erasure worker configuration")
		return 2
	}
	if !cfg.enabled {
		fmt.Fprintln(output, "bound signature erasure worker disabled")
		return 0
	}
	keys, err := loadSecrets(cfg)
	if err != nil {
		fmt.Fprintln(diagnostic, "bound signature erasure worker secret files unavailable or invalid")
		return 2
	}
	defer keys.clear()
	if err := startWorker(ctx, cfg, keys, args[0] == "check", output, diagnostic, deps); err != nil {
		fmt.Fprintln(diagnostic, "bound signature erasure worker authority unavailable")
		return 1
	}
	return 0
}

func startWorker(ctx context.Context, cfg config, keys secrets, checkOnly bool, output, diagnostic io.Writer, deps startupDependencies) error {
	startup, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	state, err := openStartupState(startup, cfg, keys)
	if err != nil {
		return err
	}
	defer state.close()
	pool, err := deps.openDB(startup, cfg, keys.dsn)
	if err != nil {
		return err
	}
	if pool != nil {
		defer pool.Close()
	}
	checkAdmission := func(ctx context.Context) error {
		if err := state.checkPin(cfg); err != nil {
			return err
		}
		return deps.checkOwner(ctx, pool, state)
	}
	checkStartup := func(ctx context.Context) error {
		if err := checkAdmission(ctx); err != nil {
			return err
		}
		return state.confirmStartup(ctx, cfg)
	}
	if err := checkStartup(startup); err != nil {
		return err
	}
	if checkOnly {
		fmt.Fprintln(output, "bound signature checkpoint, journal and owner readiness verified")
		return nil
	}

	// AWS credential discovery, STS and storage requests start here, after
	// the independent journal and exact restored owner incident agree.
	purger, err := deps.openPurger(startup, state, keys.seal)
	if err != nil {
		return err
	}
	if err := checkStartup(startup); err != nil {
		return err
	}
	worker, err := media.NewBoundSignatureErasureWorker(pool, state.namespace.Binding, state.checkpoint.JournalID,
		state.checkpoint.JournalDescriptorSHA256, state.journal, state.client, purger, cfg.drain)
	if err != nil || worker.Ready(startup) != nil {
		return errWorkerUnavailable
	}
	cancel()
	fmt.Fprintln(output, "bound signature erasure worker started")
	return runLoop(ctx, cfg.interval, worker, checkAdmission, diagnostic)
}

type jobRunner interface {
	RunOnce(context.Context) (bool, error)
}

func runLoop(ctx context.Context, interval time.Duration, worker jobRunner, checkAdmission func(context.Context) error, diagnostic io.Writer) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		gate, stopGate := context.WithTimeout(ctx, 8*time.Second)
		err := checkAdmission(gate)
		stopGate()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		// Finish the current bounded attempt on shutdown without starting
		// another one. The existing worker handles durable retry state.
		job, stopJob := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
		_, err = worker.RunOnce(job)
		stopJob()
		if err != nil {
			fmt.Fprintln(diagnostic, "bound signature erasure attempt will retry through owner policy")
		}
		timer.Reset(interval)
	}
}
