//go:build integration

package accountexport_test

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
	"github.com/yazhsab/planext4u-backend/internal/exportartifact"
)

type retirementStore struct {
	ae.ArtifactStore
	failDelete atomic.Bool
}

func (s *retirementStore) Delete(ctx context.Context, scope ae.ArtifactScope) error {
	if s.failDelete.Swap(false) {
		return ae.ErrUnavailable
	}
	return s.ArtifactStore.Delete(ctx, scope)
}

func retirementService(t *testing.T, f *fixture) *retirementStore {
	t.Helper()
	s := &retirementStore{ArtifactStore: f.loss}
	c, err := exportartifact.NewCipher(map[int][]byte{1: bytes.Repeat([]byte{7}, 32)}, 1)
	if err != nil {
		t.Fatal(err)
	}
	f.options.MaxActiveJobs = 1
	f.service, err = ae.NewService(f.pool, s, c, f.broker, f.options)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func assertRetired(t *testing.T, f *fixture, j ae.Job, cleaned bool) {
	t.Helper()
	var status, reason string
	var noAuthority, acknowledged bool
	var cutoff, expiry time.Time
	if err := f.pool.QueryRow(f.ctx, `SELECT status,error_code,credential_cipher IS NULL AND lease_token IS NULL AND lease_until IS NULL,
 artifact_cleaned_at IS NOT NULL,cutoff_at,expires_at FROM identity.account_export_jobs WHERE id=$1`, j.ID).
		Scan(&status, &reason, &noAuthority, &acknowledged, &cutoff, &expiry); err != nil {
		t.Fatal(err)
	}
	if status != "EXPIRED" || reason != "EXPORT_ACCOUNT_UNAVAILABLE" || !noAuthority || acknowledged != cleaned || !cutoff.Equal(j.CutoffAt) || !expiry.Equal(j.ExpiresAt) {
		t.Fatalf("retirement changed original bounds or retained authority: %s %s %v %v %v %v", status, reason, noAuthority, acknowledged, cutoff.Equal(j.CutoffAt), expiry.Equal(j.ExpiresAt))
	}
	var events int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM identity.account_export_events WHERE job_id=$1 AND kind='EXPIRED' AND error_code='EXPORT_ACCOUNT_UNAVAILABLE'`, j.ID).Scan(&events); err != nil || events != 1 {
		t.Fatal("early retirement must have one immutable event", events, err)
	}
}

func TestPostgresAccountExportGeneratedArtifactsRetireOnAccountClosure(t *testing.T) {
	ctx, root, raw := exportDatabase(t, "ACCOUNT_EXPORT_RETIREMENT_DATABASE_TEST_URL")
	for _, mode := range []string{"disabled", "effective-deletion", "completed-deletion", "missing-owner", "corrupt-progress"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, ctx, root, raw, time.Hour)
			retirementService(t, f)
			j := f.create(t)
			f.step(t)
			f.step(t)
			ready, err := f.service.Get(ctx, f.actor, j.ID)
			if err != nil || ready.Status != ae.Ready {
				t.Fatal("ready setup", ready.Status, err)
			}
			switch mode {
			case "corrupt-progress":
				_, err = f.pool.Exec(ctx, `UPDATE identity.account_export_jobs SET progress='{"identity.profile":{"chunks":"corrupt"}}'::jsonb WHERE id=$1`, j.ID)
				if err == nil {
					_, err = root.Exec(ctx, `UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, f.actor.SubjectID)
				}
			case "disabled":
				_, err = root.Exec(ctx, `UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, f.actor.SubjectID)
			case "effective-deletion":
				_, err = root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',clock_timestamp()-interval '1 hour',clock_timestamp()-interval '1 minute')`, uuid.NewString(), f.actor.SubjectID)
			case "completed-deletion":
				_, err = root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'COMPLETED',clock_timestamp(),clock_timestamp()+interval '1 day')`, uuid.NewString(), f.actor.SubjectID)
			case "missing-owner":
				_, err = root.Exec(ctx, `DELETE FROM identity.sessions WHERE identity_id=$1`, f.actor.SubjectID)
				if err == nil {
					_, err = root.Exec(ctx, `DELETE FROM identity.identities WHERE id=$1`, f.actor.SubjectID)
				}
			}
			if err != nil {
				t.Fatal("synthetic closure setup", err)
			}
			worked, err := f.service.CleanupOnce(ctx)
			if err != nil || !worked {
				t.Fatal("early cleanup", worked, err)
			}
			assertRetired(t, f, j, true)
			if _, _, err = f.store.Open(ctx, ae.ArtifactScope{Scope: f.actor.Scope, JobID: j.ID}); !errors.Is(err, ae.ErrExpired) {
				t.Fatal("retired ciphertext can still open", err)
			}
			if mode != "missing-owner" {
				var stillExists bool
				if err = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM identity.identities WHERE id=$1 AND tenant_id=$2)`, f.actor.SubjectID, f.actor.TenantID).Scan(&stillExists); err != nil || !stillExists {
					t.Fatal("cleanup erased source identity", stillExists, err)
				}
			}
		})
	}
	t.Run("global-account-closure-retires-both-country-scopes", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, time.Hour)
		retirementService(t, f)
		inJob := f.create(t)
		ngActor := f.actor
		ngActor.Country = "NG"
		ngActor.SessionID = uuid.NewString()
		if _, err := root.Exec(ctx, `INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,authenticated_at,last_seen_at,refresh_expires_at)VALUES($3,$1,$2,'NG','synthetic-ng-device','synthetic-ng-reference',clock_timestamp(),clock_timestamp(),clock_timestamp()+interval '1 hour')`, ngActor.SubjectID, ngActor.TenantID, ngActor.SessionID); err != nil {
			t.Fatal(err)
		}
		f.broker.mu.Lock()
		f.broker.actor = ngActor
		f.broker.mu.Unlock()
		ngJob, err := f.service.Create(ctx, ngActor, uuid.NewString(), ae.CreateRequest{Purpose: ae.Purpose}, "synthetic-original-ng-bearer")
		if err != nil || ngJob.ID == inJob.ID {
			t.Fatal("distinct country job setup", err)
		}
		if _, err = root.Exec(ctx, `UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, f.actor.SubjectID); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if worked, err := f.service.CleanupOnce(ctx); err != nil || !worked {
				t.Fatal("global account cleanup", worked, err)
			}
		}
		for _, scoped := range []struct {
			job   ae.Job
			scope ae.Scope
		}{{inJob, f.actor.Scope}, {ngJob, ngActor.Scope}} {
			assertRetired(t, f, scoped.job, true)
			if _, _, err := f.store.Stat(ctx, ae.ArtifactScope{Scope: scoped.scope, JobID: scoped.job.ID}); !errors.Is(err, ae.ErrExpired) {
				t.Fatal("country-scoped artifact was not tombstoned", scoped.scope.Country, err)
			}
		}
	})
	for _, mode := range []string{"active", "future-deletion", "cancelled-deletion", "revoked-session", "foreign-owner-deletion"} {
		t.Run("retained-"+mode, func(t *testing.T) {
			f := newFixture(t, ctx, root, raw, time.Hour)
			retirementService(t, f)
			j := f.create(t)
			var err error
			switch mode {
			case "future-deletion":
				_, err = root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',clock_timestamp(),clock_timestamp()+interval '1 day')`, uuid.NewString(), f.actor.SubjectID)
			case "cancelled-deletion":
				_, err = root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'CANCELLED',clock_timestamp()-interval '1 day',clock_timestamp()-interval '1 hour')`, uuid.NewString(), f.actor.SubjectID)
			case "revoked-session":
				_, err = root.Exec(ctx, `UPDATE identity.sessions SET revoked_at=clock_timestamp() WHERE id=$1`, f.actor.SessionID)
			case "foreign-owner-deletion":
				other := newFixture(t, ctx, root, raw, time.Hour)
				_, err = root.Exec(ctx, `UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, other.actor.SubjectID)
			}
			if err != nil {
				t.Fatal(err)
			}
			worked, err := f.service.CleanupOnce(ctx)
			if err != nil || worked {
				t.Fatal("retained owner incorrectly retired", worked, err)
			}
			var status string
			if err = f.pool.QueryRow(ctx, `SELECT status FROM identity.account_export_jobs WHERE id=$1`, j.ID).Scan(&status); err != nil || status != "QUEUED" {
				t.Fatal("retained job changed", status, err)
			}
		})
	}
	t.Run("cleanup-retries-after-reactivation-and-releases-slot-only-after-ack", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, time.Hour)
		store := retirementService(t, f)
		j := f.create(t)
		f.step(t)
		store.failDelete.Store(true)
		if _, err := root.Exec(ctx, `UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, f.actor.SubjectID); err != nil {
			t.Fatal(err)
		}
		if worked, err := f.service.CleanupOnce(ctx); !worked || !errors.Is(err, ae.ErrUnavailable) {
			t.Fatal("cleanup outage was not preserved", worked, err)
		}
		assertRetired(t, f, j, false)
		if _, err := root.Exec(ctx, `UPDATE identity.identities SET disabled_at=NULL WHERE id=$1`, f.actor.SubjectID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.Create(ctx, f.actor, uuid.NewString(), ae.CreateRequest{Purpose: ae.Purpose}, "synthetic-original-bearer"); !errors.Is(err, ae.ErrUnavailable) {
			t.Fatal("unacknowledged storage retirement bypassed quota", err)
		}
		if worked, err := f.service.CleanupOnce(ctx); err != nil || !worked {
			t.Fatal("reactivation stranded early cleanup", worked, err)
		}
		assertRetired(t, f, j, true)
		if _, err := f.service.Create(ctx, f.actor, uuid.NewString(), ae.CreateRequest{Purpose: ae.Purpose}, "synthetic-original-bearer"); err != nil {
			t.Fatal("acknowledged cleanup did not release slot", err)
		}
	})
	t.Run("in-flight-worker-cannot-recreate-retired-pages", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, time.Hour)
		retirementService(t, f)
		j := f.create(t)
		started, release := make(chan struct{}), make(chan struct{})
		f.broker.hook = func() { close(started); <-release }
		done := make(chan error, 1)
		go func() { _, err := f.service.ProcessOnce(ctx); done <- err }()
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if _, err := root.Exec(ctx, `UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, f.actor.SubjectID); err != nil {
			t.Fatal(err)
		}
		if worked, err := f.service.CleanupOnce(ctx); err != nil || !worked {
			t.Fatal(worked, err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		assertRetired(t, f, j, true)
		if _, _, err := f.store.Stat(ctx, ae.ArtifactScope{Scope: f.actor.Scope, JobID: j.ID}); !errors.Is(err, ae.ErrExpired) {
			t.Fatal("late worker recreated archive", err)
		}
	})
}
