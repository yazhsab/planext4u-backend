//go:build integration

package identity

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresIdentityErasureAssessmentScopedCurrentAndReadOnly(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "IDENTITY_ERASURE_ASSESSMENT_DATABASE_TEST_URL")
	cfg := root.Config()
	cfg.MaxConns = 1
	cfg.MinConns = 0
	cfg.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		_, err := connection.Exec(ctx, `SET ROLE planext4u_identity_runtime`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repository, err := NewPostgresRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	tenant, subject, foreignTenant, foreignSubject := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	assessment, err := NewErasureAssessment(repository, tenant, []string{"IN", "NG"})
	if err != nil {
		t.Fatal(err)
	}
	if err = assessment.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	key := []byte("synthetic-dedicated-identity-erasure-proof-key")
	handler, err := erasureassessment.NewServer(assessment, key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	client, err := erasureassessment.NewClient(server.URL, key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
		VALUES ($1,$2,'synthetic','private-provider-subject',clock_timestamp()),
		($3,$4,'synthetic','foreign-provider-subject',clock_timestamp())`, subject, tenant, foreignSubject, foreignTenant)
	exec(`INSERT INTO identity.profiles(identity_id,display_name,updated_at)
		VALUES($1,'Private display name',clock_timestamp())`, subject)
	exec(`INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)
		VALUES ($1,$2,'ANALYTICS',true,'private-consent-version',clock_timestamp(),1)`, uuid.NewString(), subject)
	exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at,revoked_at)
		VALUES ($1,$2,$3,'IN','private-device','private-reference',clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp(),NULL),
		($4,$2,$3,'NG','private-ng-device','private-ng-reference',clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp(),clock_timestamp()),
		($5,$6,$3,'IN','bad-tenant-device','bad-tenant-reference',clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp(),NULL)`,
		uuid.NewString(), subject, tenant, uuid.NewString(), uuid.NewString(), foreignSubject)

	scope := erasureassessment.Scope{TenantID: tenant, SubjectID: subject, Jurisdiction: erasureassessment.Global}
	read := func(scope erasureassessment.Scope) erasureassessment.Result {
		t.Helper()
		result, err := client.Assess(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	result := read(scope)
	if result.Lifecycle == nil || result.Lifecycle.State != erasureassessment.NotRequested ||
		len(result.Fields) != 3 || !result.Fields[0].Present || !result.Fields[1].Present || !result.Fields[2].Present {
		t.Fatalf("unexpected account evidence: %+v", result)
	}
	india := scope
	india.Jurisdiction = "IN"
	result = read(india)
	if result.Lifecycle != nil || len(result.Fields) != 1 || !result.Fields[0].Present ||
		len(result.Fields[0].Blockers) != 1 || result.Fields[0].Blockers[0] != erasureassessment.LiveSessionBlocker {
		t.Fatalf("unexpected India session evidence: %+v", result)
	}
	nigeria := scope
	nigeria.Jurisdiction = "NG"
	result = read(nigeria)
	if result.Lifecycle != nil || !result.Fields[0].Present || len(result.Fields[0].Blockers) != 0 {
		t.Fatalf("revoked Nigeria session reported as live: %+v", result)
	}
	mismatched := india
	mismatched.SubjectID = foreignSubject
	if read(mismatched).Fields[0].Present {
		t.Fatal("a mismatched identity tenant leaked session history")
	}
	mismatched.Jurisdiction = erasureassessment.Global
	if _, err = client.Assess(ctx, mismatched); !errors.Is(err, erasureassessment.ErrNotFound) {
		t.Fatal("foreign identity lookup", err)
	}
	mismatched.TenantID = foreignTenant
	if _, err = client.Assess(ctx, mismatched); !errors.Is(err, erasureassessment.ErrDenied) {
		t.Fatal("tenant outside service scope", err)
	}
	mismatched = india
	mismatched.Jurisdiction = "GB"
	if _, err = client.Assess(ctx, mismatched); !errors.Is(err, erasureassessment.ErrDenied) {
		t.Fatal("country outside service scope", err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+erasureassessment.Path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer synthetic-user-token")
	reply, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	reply.Body.Close()
	if reply.StatusCode != http.StatusUnauthorized {
		t.Fatal("user bearer request reached internal assessment", reply.StatusCode)
	}

	deletionID := uuid.NewString()
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,reason,requested_at,effective_at)
		VALUES ($1,$2,'SCHEDULED','Private reason',clock_timestamp()-interval '1 hour',clock_timestamp()+interval '1 hour')`,
		deletionID, subject)
	result = read(scope)
	if result.Lifecycle.State != erasureassessment.RecoveryPeriod || result.Lifecycle.EffectiveAt == nil ||
		!result.Lifecycle.EffectiveAt.After(result.ObservedAt) {
		t.Fatalf("future deadline misclassified: %+v", result.Lifecycle)
	}

	lock, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(ctx)
	if err = identityAuthenticationGate(ctx, lock, tenant, true); err != nil {
		t.Fatal(err)
	}
	var deadline time.Time
	if err = lock.QueryRow(ctx, `UPDATE identity.account_deletion_requests
		SET effective_at=clock_timestamp()+interval '200 milliseconds' WHERE id=$1 RETURNING effective_at`, deletionID).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	var pid int32
	if err = pool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	type observation struct {
		result erasureassessment.Result
		err    error
	}
	done := make(chan observation, 1)
	go func() {
		result, err := assessment.Assess(ctx, scope)
		done <- observation{result, err}
	}()
	wait, cancelWait := context.WithTimeout(ctx, 3*time.Second)
	defer cancelWait()
	for {
		var blocked bool
		if err = root.QueryRow(wait, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid=$1 AND locktype='advisory' AND NOT granted)`, pid).Scan(&blocked); err != nil {
			t.Fatal("assessment did not wait on identity authority", err)
		}
		if blocked {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err = root.Exec(ctx, `SELECT pg_sleep(GREATEST(0, EXTRACT(EPOCH FROM ($1::timestamptz-clock_timestamp()))))`, deadline); err != nil {
		t.Fatal(err)
	}
	if err = lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	observed := <-done
	if observed.err != nil || observed.result.Lifecycle == nil || observed.result.Lifecycle.State != erasureassessment.Effective ||
		observed.result.ObservedAt.Before(deadline) || !observed.result.Lifecycle.EffectiveAt.Equal(deadline) {
		t.Fatalf("deadline after authority wait: %+v", observed)
	}

	exec(`UPDATE identity.account_deletion_requests SET status='COMPLETED' WHERE id=$1`, deletionID)
	completed := read(scope)
	if completed.Lifecycle.State != erasureassessment.Completed || !completed.Fields[0].Present {
		t.Fatal("completed lifecycle concealed retained source evidence")
	}
	body, err := json.Marshal(completed)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{subject, tenant, deletionID, "Private reason", "Private display name", "private-provider-subject", "private-consent-version", "private-device"} {
		if strings.Contains(string(body), private) {
			t.Fatal("assessment exposed a confidential source field")
		}
	}
	exec(`REVOKE SELECT ON identity.consent_evidence FROM planext4u_identity_runtime`)
	if err = assessment.Ready(ctx); !errors.Is(err, erasureassessment.ErrUnavailable) {
		t.Fatal("readiness accepted missing source grant", err)
	}
	if _, err = client.Assess(ctx, scope); !errors.Is(err, erasureassessment.ErrUnavailable) {
		t.Fatal("source grant failure yielded conclusive evidence", err)
	}
}
