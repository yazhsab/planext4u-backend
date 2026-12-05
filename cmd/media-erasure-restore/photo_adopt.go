//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func (s *photoPinnedSource) stagedPlan(ctx context.Context) (media.BoundPhotoRestorePlan, error) {
	if err := s.check(ctx); err != nil {
		return media.BoundPhotoRestorePlan{}, err
	}
	plan, err := media.LoadBoundPhotoRecoveryReconciliationPlan(ctx, s.pin, s.journal, s.store, s.verifier, s.config.maxFiles)
	if err != nil || s.check(ctx) != nil {
		return media.BoundPhotoRestorePlan{}, errRestoreBlocked
	}
	if _, err := s.store.PinnedRestoreLatest(ctx, s.pin); err != nil {
		return media.BoundPhotoRestorePlan{}, errRestoreBlocked
	}
	return plan, nil
}

func runStagedPhotoRecovery(ctx context.Context, phase string, value func(string) string, output, diagnostic io.Writer) int {
	if value("PHOTO_RECOVERY_ENABLED") != "true" {
		fmt.Fprintln(diagnostic, "fresh photo recovery is disabled")
		return 2
	}
	cfg, err := loadRestoreConfig(value, false)
	if err != nil {
		fmt.Fprintln(diagnostic, "invalid staged photo recovery configuration")
		return 2
	}
	cfg.databaseName, cfg.databaseURLFile = value("DATABASE_NAME"), value("DATABASE_URL_FILE")
	login := value("DATABASE_LOGIN_ROLE")
	if !scratchDatabaseName(cfg.databaseName) || !photoSQLName.MatchString(login) || login == "planext4u_media_owner" ||
		checkOriginalRecoveryFiles(cfg, []string{cfg.pinFile, cfg.journalKeyFile, cfg.verifierFile, cfg.databaseURLFile}) != nil {
		fmt.Fprintln(diagnostic, "invalid staged photo owner configuration")
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	source, err := openPhotoPinnedSource(ctx, cfg)
	if err != nil {
		fmt.Fprintln(diagnostic, "independent staged photo source unavailable")
		return 1
	}
	defer source.close()
	plan, err := source.stagedPlan(ctx)
	if err != nil {
		fmt.Fprintln(diagnostic, "staged photo successor does not reconcile")
		return 1
	}
	pool, err := openStagedPhotoOwner(ctx, cfg, login)
	if err != nil {
		fmt.Fprintln(diagnostic, "staged photo owner unavailable")
		return 1
	}
	defer pool.Close()
	if phase == "adopt-photo-recovery" {
		signer, err := loadRecoverySigner(photoRecoverySignerValues(value), cfg)
		if err != nil {
			fmt.Fprintln(diagnostic, "independent photo completion signer unavailable")
			return 2
		}
		defer clear(signer)
		check := func(ctx context.Context) error {
			if source.check(ctx) != nil {
				return errRestoreBlocked
			}
			current, err := loadRecoverySigner(photoRecoverySignerValues(value), cfg)
			defer clear(current)
			if err != nil || !bytes.Equal(current, signer) {
				return errRestoreBlocked
			}
			return nil
		}
		guard, err := media.NewBoundPhotoRecoveryCompletion(pool, source.pin, check)
		if err != nil {
			fmt.Fprintln(diagnostic, "photo completion owner guard unavailable")
			return 1
		}
		authority, err := mediaerasurejournal.NewProtectionAuthority(source.journal, source.store, cfg.maxFiles, signer)
		if err != nil || authority.AdoptPhotoVerifiedRecoveryCompletion(ctx, source.pin, guard) != nil {
			fmt.Fprintln(diagnostic, "photo completion adoption blocked; keep the serving gate closed")
			return 1
		}
		result := plan.Summary()
		result.Status = "ADOPTED"
		if json.NewEncoder(output).Encode(result) != nil {
			return 1
		}
		return 3
	}
	if phase != "reconcile-photo-recovery" || value("RECOVERY_SIGNING_SEED_FILE") != "" {
		fmt.Fprintln(diagnostic, "invalid read-only staged photo phase")
		return 2
	}
	provider, err := loadApprovedPhotoProvider("verify-photo-recovery", value, source, approvedPhotoProduction)
	if err != nil {
		fmt.Fprintln(diagnostic, "staged photo recovery reader unavailable")
		return 2
	}
	defer provider.close()
	lazy := &stagedPhotoRecoveryVerifier{source: source, provider: provider}
	restorer, err := media.NewBoundPhotoRestorer(pool, plan)
	if err != nil {
		fmt.Fprintln(diagnostic, "staged photo restorer unavailable")
		return 1
	}
	check := func(ctx context.Context) error {
		current, err := source.stagedPlan(ctx)
		if err != nil || current.Checkpoint() != plan.Checkpoint() {
			return errRestoreBlocked
		}
		return provider.checkSecret()
	}
	result, err := restorer.Reconcile(ctx, lazy, check)
	if err != nil {
		fmt.Fprintln(diagnostic, "staged photo reconciliation blocked; keep the serving gate closed")
		return 1
	}
	if result.Status == "RELEASED" {
		result.Status = "OWNER_RECONCILED"
	}
	if json.NewEncoder(output).Encode(result) != nil {
		return 1
	}
	return 3
}

type stagedPhotoRecoveryVerifier struct {
	source   *photoPinnedSource
	provider *approvedPhotoProvider
	verifier media.BoundPhotoRestoreVerifier
}

func (v *stagedPhotoRecoveryVerifier) VerifyPhotoBundleRestore(ctx context.Context, status mediaerasurejournal.Status) (string, time.Time, error) {
	if v == nil || v.source == nil || v.provider == nil || v.source.check(ctx) != nil || v.provider.checkSecret() != nil {
		return "", time.Time{}, errRestoreBlocked
	}
	if v.verifier == nil {
		base, err := v.provider.deps.loadAWS(ctx, v.provider.cfg.Binding)
		if err != nil || v.source.check(ctx) != nil || v.provider.checkSecret() != nil {
			return "", time.Time{}, errRestoreBlocked
		}
		reader, err := v.provider.deps.verifier(ctx, base, v.provider.cfg, v.provider.reader, v.provider.seal)
		if err != nil {
			return "", time.Time{}, errRestoreBlocked
		}
		var ok bool
		v.verifier, ok = reader.(media.BoundPhotoRestoreVerifier)
		if !ok {
			return "", time.Time{}, errRestoreBlocked
		}
	}
	proof, at, err := v.verifier.VerifyPhotoBundleRestore(ctx, status)
	if err != nil || v.source.check(ctx) != nil || v.provider.checkSecret() != nil {
		return "", time.Time{}, errRestoreBlocked
	}
	return proof, at, nil
}

func openStagedPhotoOwner(ctx context.Context, cfg restoreConfig, login string) (*pgxpool.Pool, error) {
	dsn, err := readPrivateFile(cfg.databaseURLFile, 4096)
	if err != nil {
		return nil, errRestoreBlocked
	}
	defer clear(dsn)
	settings, err := originalRecoveryDatabaseConfig(strings.TrimSpace(string(dsn)), originalRecoveryConfig{source: cfg, login: login})
	if err != nil {
		return nil, err
	}
	settings.ConnConfig.RuntimeParams["application_name"] = "media-photo-staged-recovery"
	settings.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		return initializePhotoRestoreOwner(ctx, c, login, cfg.databaseName)
	}
	pool, err := pgxpool.NewWithConfig(ctx, settings)
	if err != nil {
		return nil, errRestoreBlocked
	}
	if pool.Ping(ctx) != nil {
		pool.Close()
		return nil, errRestoreBlocked
	}
	return pool, nil
}
