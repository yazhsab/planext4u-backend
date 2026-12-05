//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func TestPhotoRecoveryCommandRejectsMissingAndAliasedAuthorityBeforeDatabase(t *testing.T) {
	for _, name := range []string{"missing receipt", "provider disabled", "missing signer", "journal key as signer", "absent selected receipt"} {
		t.Run(name, func(t *testing.T) {
			f := photoFixtureSource(t, true, false)
			f.env["PROVIDER_ENABLED"] = "true"
			f.env["PENDING_RECEIPT_SHA256"] = strings.Repeat("a", 64)
			want := 2
			switch name {
			case "missing receipt":
				delete(f.env, "PENDING_RECEIPT_SHA256")
			case "provider disabled":
				f.env["PROVIDER_ENABLED"] = "false"
			case "journal key as signer":
				f.env["RECOVERY_SIGNING_SEED_FILE"] = f.config.journalKeyFile
			case "absent selected receipt":
				f.env["RECOVERY_SIGNING_SEED_FILE"] = f.config.pinFile + ".signer"
				if err := os.WriteFile(f.env["RECOVERY_SIGNING_SEED_FILE"], bytes.Repeat([]byte{7}, 32), 0600); err != nil {
					t.Fatal(err)
				}
				want = 1
			}
			deps := photoRestoreDependencies{openDatabase: func(context.Context, restoreConfig, string) (*pgxpool.Pool, error) {
				t.Fatal("invalid recovery request opened database credentials")
				return nil, media.ErrDependency
			}}
			var out, diag bytes.Buffer
			if code := runPhotoRestore(t.Context(), "recover-photo-pending", f.getenv, &out, &diag, deps); code != want || out.Len() != 0 {
				t.Fatal("wrong invalid recovery result", code, out.String(), diag.String())
			}
		})
	}
}

func TestPhotoRecoveryCommandDispatchUsesSeparatePhotoConfiguration(t *testing.T) {
	f := photoFixtureSource(t, true, false)
	var out, diag bytes.Buffer
	if code := run(t.Context(), []string{"recover-photo-pending"}, f.getenv, &out, &diag, nil); code != 2 ||
		!strings.Contains(diag.String(), "photo pending receipt") || strings.Contains(diag.String(), "usage:") {
		t.Fatal("photo recovery was not dispatched to its separate operator", code, diag.String())
	}
}

func TestPhotoRestoreSourceRejectsChangedJournalCredential(t *testing.T) {
	f := photoFixtureSource(t, true, false)
	source, err := openPhotoPinnedSource(t.Context(), f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer source.close()
	if err := source.check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config.journalKeyFile, bytes.Repeat([]byte{5}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if err := source.check(t.Context()); err == nil {
		t.Fatal("an active journal-key change was ignored")
	}
}
