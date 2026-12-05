//go:build integration

package adminshell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/notification"
)

func TestPostgresNotificationPreferenceErasureApprovedScopedAtomic(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "NOTIFICATION_PREFERENCE_ERASURE_DATABASE_TEST_URL")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	runtimePool := func(role string) *pgxpool.Pool {
		t.Helper()
		cfg := root.Config()
		cfg.MaxConns, cfg.MinConns = 1, 0
		cfg.ConnConfig.RuntimeParams["application_name"] = "preference-erasure-test-" + role
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, "SET ROLE "+role)
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	adminPool := runtimePool("planext4u_admin_runtime")
	notificationPool := runtimePool("planext4u_notification_runtime")
	var now time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	tenant, foreignTenant := uuid.NewString(), uuid.NewString()
	newPrincipal := func(tenant, country string) Principal {
		return Principal{SessionID: uuid.NewString(), DisplayName: "Synthetic erasure administrator", TenantID: tenant,
			SubjectID: uuid.NewString(), SelectedCountry: country, AllowedCountries: []string{country},
			Roles: []Role{RoleSuperAdmin}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
	}
	requester, approver := newPrincipal(tenant, "IN"), newPrincipal(tenant, "IN")
	requesterNG, approverNG := requester, approver
	requesterNG.SessionID, requesterNG.SelectedCountry = uuid.NewString(), "NG"
	requesterNG.AllowedCountries = []string{"NG"}
	approverNG.SessionID, approverNG.SelectedCountry = uuid.NewString(), "NG"
	approverNG.AllowedCountries = []string{"NG"}
	store, err := NewMemorySessionStore(clock)
	if err != nil {
		t.Fatal(err)
	}
	tokenA, tokenB := issue(t, store, requester), issue(t, store, approver)
	tokenANG, tokenBNG := issue(t, store, requesterNG), issue(t, store, approverNG)
	tokenForeign := issue(t, store, newPrincipal(foreignTenant, "IN"))
	registry, err := erasurepolicy.NewService(adminPool)
	if err != nil {
		t.Fatal(err)
	}
	live, err := adminpolicy.NewService(adminPool, clock)
	if err != nil {
		t.Fatal(err)
	}
	live.SetErasureRegistryEnabled(true)
	fallback, err := adminops.NewPostgresDomainExecutor(adminPool, clock)
	if err != nil {
		t.Fatal(err)
	}
	executor, err := adminops.NewErasureExecutor(registry, live, fallback, true, clock)
	if err != nil {
		t.Fatal(err)
	}
	router, err := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainPolicy: executor})
	if err != nil {
		t.Fatal(err)
	}
	ops, err := adminops.NewPostgresService(adminPool, clock, router)
	if err != nil {
		t.Fatal(err)
	}
	ops.SetAuthorizer(live)
	const origin = "https://admin.planext4u.net"
	handler := &Handler{sessions: store, clock: clock, policy: live, erasureRead: live, erasureRegistry: registry,
		operations: ops, requireMFA: true, allowedOrigins: map[string]bool{origin: true}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/v1/policies/data-erasure", handler.erasureWorkspace)
	mux.HandleFunc("POST /admin/api/v1/operations", handler.submitOperation)
	mux.HandleFunc("POST /admin/api/v1/operations/{change_id}/approve", handler.approveOperation)
	call := func(method, path, token, correlation string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		var body []byte
		if payload != nil {
			var err error
			body, err = json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		req.Header.Set("Origin", origin)
		req.Header.Set("X-CSRF-Token", resolveCSRF(t, store, token))
		req.Header.Set("X-Correlation-ID", correlation)
		out := httptest.NewRecorder()
		mux.ServeHTTP(out, req)
		return out
	}
	wantStatus := func(out *httptest.ResponseRecorder, status int) {
		t.Helper()
		if out.Code != status {
			t.Fatalf("wanted HTTP %d, got %d: %s", status, out.Code, out.Body)
		}
	}
	propose := func(token, action, target, correlation string, payload map[string]any) *httptest.ResponseRecorder {
		return call(http.MethodPost, "/admin/api/v1/operations", token, correlation,
			map[string]any{"domain": "POLICY", "action": action, "target_id": target,
				"reason": "Synthetic notification preference governance", "payload": payload})
	}
	submit := func(token, action, target, correlation string, payload map[string]any) adminops.Change {
		t.Helper()
		out := propose(token, action, target, correlation, payload)
		wantStatus(out, http.StatusCreated)
		var c adminops.Change
		if err := json.Unmarshal(out.Body.Bytes(), &c); err != nil || c.Status != adminops.StatusPending || c.Risk != adminops.RiskHigh {
			t.Fatalf("proposal did not enter independent approval: %v %s", err, out.Body)
		}
		return c
	}
	approve := func(token string, c adminops.Change) *httptest.ResponseRecorder {
		return call(http.MethodPost, "/admin/api/v1/operations/"+c.ID+"/approve", token, "approval-"+uuid.NewString(),
			map[string]any{"expected_revision": c.Revision})
	}
	apply := func(a, b, action, target string, payload map[string]any) adminops.Change {
		t.Helper()
		c := submit(a, action, target, "proposal-"+uuid.NewString(), payload)
		wantStatus(approve(b, c), http.StatusOK)
		return c
	}
	bind := func(who, country string, roles []string) {
		t.Helper()
		exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
			VALUES($1,$2,$3,$4,1,clock_timestamp()) ON CONFLICT (tenant_id,country,subject_id)
			DO UPDATE SET roles=EXCLUDED.roles,revision=configuration.admin_role_bindings.revision+1,updated_at=clock_timestamp()`,
			tenant, country, who, roles)
	}
	super := []string{adminpolicy.SuperAdmin}
	bind(requester.SubjectID, "IN", super)
	bind(approver.SubjectID, "IN", super)

	cipher, err := notification.NewAESGCMTokenCipher(map[int][]byte{1: bytes.Repeat([]byte{0x3c}, 32)}, 1)
	if err != nil {
		t.Fatal(err)
	}
	notificationRepo, err := notification.NewPostgresRepository(notificationPool, cipher)
	if err != nil {
		t.Fatal(err)
	}
	if err = notificationRepo.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	due, future, cancelled, foreignSubject := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	seedIdentity := func(tenantID, subject, status string, deadline time.Time) {
		t.Helper()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
			VALUES($1,$2,'synthetic',$1,clock_timestamp())`, subject, tenantID)
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
			VALUES($1,$2,$3,$4,$5)`, uuid.NewString(), subject, status, now.Add(-24*time.Hour), deadline)
	}
	seedIdentity(tenant, due, "SCHEDULED", now.Add(-time.Minute))
	seedIdentity(tenant, future, "SCHEDULED", now.Add(time.Hour))
	seedIdentity(tenant, cancelled, "CANCELLED", now.Add(-time.Minute))
	seedIdentity(foreignTenant, foreignSubject, "COMPLETED", now.Add(-time.Minute))
	preference := func(tenantID, subject string, channel notification.Channel) notification.Preference {
		return notification.Preference{TenantID: tenantID, SubjectID: subject, Purpose: notification.PurposeMarketing,
			Channel: channel, Enabled: true, Version: 1, UpdatedAt: now}
	}
	for _, p := range []notification.Preference{
		preference(tenant, due, notification.ChannelPush), preference(tenant, due, notification.ChannelEmail),
		preference(tenant, future, notification.ChannelPush), preference(tenant, cancelled, notification.ChannelPush),
		preference(tenant, foreignSubject, notification.ChannelPush), preference(foreignTenant, due, notification.ChannelPush),
		preference(foreignTenant, foreignSubject, notification.ChannelPush),
	} {
		if err = notificationRepo.SavePreference(ctx, p, 0); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO notification.consents(tenant_id,subject_id,purpose,granted,version,updated_at)
		VALUES($1,$2,'MARKETING',true,1,clock_timestamp())`, tenant, due)
	preferenceCount := func(tenantID, subject string, want int) {
		t.Helper()
		var count int
		if err := root.QueryRow(ctx, `SELECT count(*) FROM notification.preferences WHERE tenant_id=$1 AND subject_id=$2`, tenantID, subject).Scan(&count); err != nil || count != want {
			t.Fatalf("unexpected scoped preference count %d, wanted %d: %v", count, want, err)
		}
	}

	globalEvidence := uuid.NewString()
	erase := func(jurisdiction string, revision int, evidence string) map[string]any {
		return map[string]any{"jurisdiction": jurisdiction, "expected_revision": revision, "evidence_id": evidence}
	}
	duePayload := erase("GLOBAL", 1, globalEvidence)
	eraseAction := erasurepolicy.EraseNotificationPreferences
	// The registry is available, while owner erasure has its own default-off gate.
	wantStatus(propose(tokenA, eraseAction, due, "disabled-"+uuid.NewString(), duePayload), http.StatusForbidden)
	preferenceCount(tenant, due, 2)
	registry.SetNotificationPreferenceErasureEnabled(true)
	live.SetNotificationPreferenceErasureEnabled(true)
	if err = registry.Ready(ctx); err != nil {
		t.Fatal("restricted erasure readiness", err)
	}
	bind(requester.SubjectID, "IN", []string{})
	bind(requester.SubjectID, "NG", super)
	wantStatus(propose(tokenA, eraseAction, due, "foreign-authority-only-"+uuid.NewString(), duePayload), http.StatusForbidden)
	bind(requester.SubjectID, "IN", super)
	bind(requester.SubjectID, "NG", []string{})
	wantStatus(propose(tokenA, eraseAction, due, "country-only-"+uuid.NewString(), erase("IN", 1, globalEvidence)), http.StatusUnprocessableEntity)

	evidencePayload := func(country string) map[string]any {
		return map[string]any{"jurisdiction": country, "expected_revision": 0, "reference": uuid.NewString(), "sha256": strings.Repeat("a", 64)}
	}
	globalRegistration := submit(tokenA, erasurepolicy.RegisterEvidence, globalEvidence, "global-evidence-"+uuid.NewString(), evidencePayload("GLOBAL"))
	bind(approver.SubjectID, "IN", []string{})
	wantStatus(approve(tokenB, globalRegistration), http.StatusForbidden)
	bind(approver.SubjectID, "IN", super)
	wantStatus(approve(tokenB, globalRegistration), http.StatusOK)
	apply(tokenA, tokenB, erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, map[string]any{
		"jurisdiction": "GLOBAL", "expected_revision": 0, "evidence_id": globalEvidence, "catalog_fingerprint": erasurepolicy.CatalogFingerprint(),
		"rules": []erasurepolicy.Rule{{FieldID: erasurepolicy.NotificationPreferencesField, Trigger: "EFFECTIVE_ACCOUNT_DELETION", Decision: "ERASE"}},
	})

	// An owner function call cannot substitute an unapproved change reference.
	var outcome string
	if err = adminPool.QueryRow(ctx, `SELECT notification.execute_india_preference_erasure($1,$2,$3,1,$4,$5)`,
		tenant, due, "change-"+strings.Repeat("c", 64), globalEvidence, erasurepolicy.CatalogFingerprint()).Scan(&outcome); err != nil || outcome != "BLOCKED" {
		t.Fatalf("unapproved owner erasure: outcome %q, error %v", outcome, err)
	}
	if err = adminPool.QueryRow(ctx, `SELECT notification.execute_preference_erasure($1,$2,$3,1,$4,$5)`, tenant, due, "change-"+strings.Repeat("c", 64), globalEvidence, erasurepolicy.CatalogFingerprint()).Scan(&outcome); err == nil {
		t.Fatal("ordinary Admin can call the legacy global execution entry point")
	}
	if _, err = adminPool.Exec(ctx, `DELETE FROM notification.preferences WHERE false`); err == nil {
		t.Fatal("admin runtime has direct notification delete privilege")
	}
	checkPending := func(c adminops.Change) {
		t.Helper()
		var status adminops.Status
		var revision int64
		var hasApprover, hasReceipt, hasAudit bool
		if err := root.QueryRow(ctx, `SELECT c.status,c.revision,c.approved_by IS NOT NULL,
			EXISTS (SELECT 1 FROM notification.preference_erasure_receipts r WHERE r.change_id=c.id),
			EXISTS (SELECT 1 FROM admin.operation_events e WHERE e.tenant_id=c.tenant_id AND e.country=c.country
				AND e.target_id=c.command->>'target_id' AND e.correlation_id=c.command->>'correlation_id'
				AND e.action='POLICY.ERASE_NOTIFICATION_PREFERENCES' AND e.reason='FOUR_EYES_APPROVED')
			FROM admin.changes c WHERE c.id=$1`, c.ID).Scan(&status, &revision, &hasApprover, &hasReceipt, &hasAudit); err != nil ||
			status != adminops.StatusPending || revision != c.Revision || hasApprover || hasReceipt || hasAudit {
			t.Fatalf("denial or failure left a partial commit: %s/%d approver=%v receipt=%v audit=%v error=%v",
				status, revision, hasApprover, hasReceipt, hasAudit, err)
		}
	}
	checkBlocked := func(c adminops.Change) {
		t.Helper()
		out := approve(tokenB, c)
		wantStatus(out, http.StatusConflict)
		if !strings.Contains(out.Body.String(), "ERASURE_EXECUTION_BLOCKED") {
			t.Fatalf("expected owner denial: %s", out.Body)
		}
		checkPending(c)
	}
	for _, blocked := range []struct {
		subject string
		payload map[string]any
		count   int
	}{
		{future, duePayload, 1},
		{cancelled, duePayload, 1},
		{foreignSubject, duePayload, 1},
		{due, erase("GLOBAL", 2, globalEvidence), 2},
		{due, erase("GLOBAL", 1, uuid.NewString()), 2},
	} {
		checkBlocked(submit(tokenA, eraseAction, blocked.subject, "blocked-"+uuid.NewString(), blocked.payload))
		preferenceCount(tenant, blocked.subject, blocked.count)
	}
	holdEvidence, releaseEvidence, hold := uuid.NewString(), uuid.NewString(), uuid.NewString()
	bind(requester.SubjectID, "NG", super)
	bind(approver.SubjectID, "NG", super)
	wantStatus(propose(tokenANG, erasurepolicy.RegisterEvidence, uuid.NewString(), "foreign-global-"+uuid.NewString(), evidencePayload("GLOBAL")), http.StatusForbidden)
	apply(tokenANG, tokenBNG, erasurepolicy.RegisterEvidence, holdEvidence, evidencePayload("NG"))
	apply(tokenANG, tokenBNG, erasurepolicy.RegisterEvidence, releaseEvidence, evidencePayload("NG"))
	apply(tokenANG, tokenBNG, erasurepolicy.PlaceHold, hold, map[string]any{
		"jurisdiction": "NG", "expected_revision": 0, "subject_id": due, "field_id": "*", "evidence_id": holdEvidence, "reason_code": "LEGAL_REVIEW",
	})
	dueCorrelation := "due-" + uuid.NewString()
	c := submit(tokenA, eraseAction, due, dueCorrelation, duePayload)
	wantStatus(approve(tokenA, c), http.StatusConflict)
	wantStatus(approve(tokenBNG, c), http.StatusNotFound)
	wantStatus(approve(tokenForeign, c), http.StatusNotFound)
	bind(approver.SubjectID, "IN", []string{})
	wantStatus(approve(tokenB, c), http.StatusForbidden)
	bind(approver.SubjectID, "IN", super)
	checkBlocked(c)
	preferenceCount(tenant, due, 2)
	apply(tokenANG, tokenBNG, erasurepolicy.ReleaseHold, hold, erase("NG", 1, releaseEvidence))
	bind(requester.SubjectID, "NG", []string{})
	bind(approver.SubjectID, "NG", []string{})

	exec(`CREATE FUNCTION notification.test_preference_erasure_receipt_failure() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'synthetic receipt failure after preference deletion'; END $$`)
	exec(`CREATE TRIGGER test_preference_erasure_receipt_failure BEFORE INSERT ON notification.preference_erasure_receipts
		FOR EACH ROW EXECUTE FUNCTION notification.test_preference_erasure_receipt_failure()`)
	wantStatus(approve(tokenB, c), http.StatusServiceUnavailable)
	checkPending(c)
	preferenceCount(tenant, due, 2)
	exec(`DROP TRIGGER test_preference_erasure_receipt_failure ON notification.preference_erasure_receipts`)
	exec(`DROP FUNCTION notification.test_preference_erasure_receipt_failure()`)

	// Start the writer statement before erasure, but delay its guard until
	// after the receipt commits. The guard must read the current receipt.
	exec(`CREATE FUNCTION notification.test_preference_writer_pause() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock(110822, 981); RETURN NEW; END $$`)
	exec(`CREATE TRIGGER a_test_preference_writer_pause BEFORE INSERT ON notification.preferences
		FOR EACH ROW EXECUTE FUNCTION notification.test_preference_writer_pause()`)
	gate, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback(ctx)
	if _, err = gate.Exec(ctx, `SELECT pg_advisory_xact_lock(110822, 981)`); err != nil {
		t.Fatal(err)
	}
	writerCtx, stopWriter := context.WithTimeout(ctx, 10*time.Second)
	defer stopWriter()
	writer := make(chan error, 1)
	go func() {
		writer <- notificationRepo.SavePreference(writerCtx, preference(tenant, due, notification.ChannelInApp), 0)
	}()
	waitCtx, stopWait := context.WithTimeout(ctx, 2*time.Second)
	writerBlocked := false
	for !writerBlocked && waitCtx.Err() == nil {
		err = root.QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE application_name='preference-erasure-test-planext4u_notification_runtime'
			AND wait_event_type='Lock' AND wait_event='advisory')`).Scan(&writerBlocked)
		if err != nil {
			break
		}
		if !writerBlocked {
			time.Sleep(5 * time.Millisecond)
		}
	}
	stopWait()
	if !writerBlocked {
		t.Fatalf("preference writer did not reach pause trigger: %v", err)
	}
	wantStatus(approve(tokenB, c), http.StatusOK)
	if err = gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-writer; !errors.Is(err, notification.ErrConflict) {
		t.Fatalf("writer using pre-erasure statement snapshot recreated a preference: %v", err)
	}
	exec(`DROP TRIGGER a_test_preference_writer_pause ON notification.preferences`)
	exec(`DROP FUNCTION notification.test_preference_writer_pause()`)
	preferenceCount(tenant, due, 0)
	preferenceCount(foreignTenant, due, 1)
	preferenceCount(tenant, future, 1)
	preferenceCount(tenant, cancelled, 1)
	preferenceCount(foreignTenant, foreignSubject, 1)
	if consent, found, err := notificationRepo.Consent(ctx, tenant, due, notification.PurposeMarketing); err != nil || !found || !consent.Granted {
		t.Fatalf("preference-only erasure changed consent: found %v, error %v", found, err)
	}
	checkReceipt := func() time.Time {
		t.Helper()
		var change, evidence string
		var removed, audits int
		var revision int64
		var at time.Time
		if err := root.QueryRow(ctx, `SELECT r.change_id,r.evidence_id::text,r.removed_count,r.policy_revision,r.erased_at,
			(SELECT count(*) FROM admin.operation_events e WHERE e.tenant_id=r.tenant_id AND e.target_id=r.subject_id
				AND e.action='POLICY.ERASE_NOTIFICATION_PREFERENCES' AND e.reason='FOUR_EYES_APPROVED' AND e.correlation_id=$3)
			FROM notification.preference_erasure_receipts r WHERE tenant_id=$1 AND subject_id=$2`, tenant, due, dueCorrelation).
			Scan(&change, &evidence, &removed, &revision, &at, &audits); err != nil ||
			change != c.ID || evidence != globalEvidence || removed != 2 || revision != 1 || audits != 1 || at.IsZero() {
			t.Fatalf("expected one exact owner and audit receipt: %q %q %d %d %v %d, %v", change, evidence, removed, revision, at, audits, err)
		}
		return at
	}
	erasedAt := checkReceipt()
	wantStatus(approve(tokenB, c), http.StatusOK)
	bind(approver.SubjectID, "IN", []string{})
	wantStatus(approve(tokenB, c), http.StatusForbidden)
	bind(approver.SubjectID, "IN", super)
	replay := propose(tokenA, eraseAction, due, dueCorrelation, duePayload)
	wantStatus(replay, http.StatusCreated)
	var replayed adminops.Change
	if err = json.Unmarshal(replay.Body.Bytes(), &replayed); err != nil || replayed.ID != c.ID ||
		replayed.Status != adminops.StatusExecuted || replayed.Revision != c.Revision+1 {
		t.Fatalf("request retry did not recover original approval: %s, %v", replay.Body, err)
	}
	checkBlocked(submit(tokenA, eraseAction, due, "second-erasure-"+uuid.NewString(), duePayload))
	if at := checkReceipt(); !at.Equal(erasedAt) {
		t.Fatal("retry rewrote owner receipt")
	}

	for _, sql := range []string{
		`UPDATE notification.preference_erasure_receipts SET removed_count=0 WHERE tenant_id=$1 AND subject_id=$2`,
		`DELETE FROM notification.preference_erasure_receipts WHERE tenant_id=$1 AND subject_id=$2`,
		`TRUNCATE notification.preference_erasure_receipts`,
	} {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_notification_owner`); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if strings.Contains(sql, "$1") {
			_, err = tx.Exec(ctx, sql, tenant, due)
		} else {
			_, err = tx.Exec(ctx, sql)
		}
		_ = tx.Rollback(ctx)
		if err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("owner receipt mutation did not hit immutable trigger: %v", err)
		}
	}
	if _, err = notificationPool.Exec(ctx, `SELECT 1 FROM notification.preference_erasure_receipts`); err == nil {
		t.Fatal("notification runtime may read raw owner receipts")
	}
	restored := preference(tenant, due, notification.ChannelPush)
	if err = notificationRepo.SavePreference(ctx, restored, 0); !errors.Is(err, notification.ErrConflict) {
		t.Fatalf("runtime recreated an erased preference: %v", err)
	}
	preferenceCount(tenant, due, 0)
	// Simulate an old preference restored behind runtime triggers. The owner
	// read path must suppress it using the surviving receipt.
	exec(`ALTER TABLE notification.preferences DISABLE TRIGGER protect_erased_preference`)
	exec(`INSERT INTO notification.preferences(tenant_id,subject_id,purpose,channel,enabled,version,updated_at)
		VALUES($1,$2,'MARKETING','PUSH',true,1,clock_timestamp())`, tenant, due)
	exec(`ALTER TABLE notification.preferences ENABLE TRIGGER protect_erased_preference`)
	preferenceCount(tenant, due, 1)
	if _, found, err := notificationRepo.Preference(ctx, tenant, due, notification.PurposeMarketing, notification.ChannelPush); err != nil || found {
		t.Fatalf("owner read exposed restored preference: found %v, error %v", found, err)
	}
	restored.Version = 2
	if err = notificationRepo.SavePreference(ctx, restored, 1); !errors.Is(err, notification.ErrConflict) {
		t.Fatalf("runtime modified a restored erased preference: %v", err)
	}
	const reapplySQL = `SELECT notification.reapply_restored_preference_erasure($1,$2,$3)`
	for _, pool := range []*pgxpool.Pool{adminPool, notificationPool} {
		var deleted int
		if err := pool.QueryRow(ctx, reapplySQL, tenant, due, c.ID).Scan(&deleted); err == nil {
			t.Fatal("runtime is authorized to replay an offline restore purge")
		}
	}
	reapply := func(change string) (int, error) {
		t.Helper()
		tx, err := root.Begin(ctx)
		if err != nil {
			return 0, err
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_notification_owner`); err != nil {
			return 0, err
		}
		var removed int
		if err = tx.QueryRow(ctx, reapplySQL, tenant, due, change).Scan(&removed); err != nil {
			return 0, err
		}
		return removed, tx.Commit(ctx)
	}
	if _, err = reapply("change-" + strings.Repeat("d", 64)); err == nil {
		t.Fatal("restore replay accepted the wrong immutable receipt")
	}
	preferenceCount(tenant, due, 1)
	for _, want := range []int{1, 0} {
		if removed, err := reapply(c.ID); err != nil || removed != want {
			t.Fatalf("restore replay removed %d rows, wanted %d: %v", removed, want, err)
		}
	}
	preferenceCount(tenant, due, 0)
	preferenceCount(foreignTenant, due, 1)
	if at := checkReceipt(); !at.Equal(erasedAt) {
		t.Fatal("restoration replay rewrote owner receipt")
	}
	t.Run("historical foreign approval cannot execute India erasure", func(t *testing.T) {
		foreignChange := "change-" + strings.Repeat("e", 64)
		foreignCorrelation := "foreign-approved-" + uuid.NewString()
		exec(`INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
   SELECT $1,revision,tenant_id,'NG',jsonb_set(command,'{correlation_id}',to_jsonb($2::text)),risk,status,requested_by,approved_by,created_at,updated_at FROM admin.changes WHERE id=$3`, foreignChange, foreignCorrelation, c.ID)
		exec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
   SELECT tenant_id,'NG',approved_by,'POLICY.ERASE_NOTIFICATION_PREFERENCES',command->>'target_id','SUCCEEDED','FOUR_EYES_APPROVED',$2,clock_timestamp() FROM admin.changes WHERE id=$1`, foreignChange, foreignCorrelation)
		var legacy, india bool
		if err := root.QueryRow(ctx, `SELECT admin.notification_preference_erasure_approved($1,$2,$3,1,$4),admin.india_notification_preference_erasure_approved($1,$2,$3,1,$4)`, tenant, due, foreignChange, globalEvidence).Scan(&legacy, &india); err != nil || !legacy || india {
			t.Fatal("India approval contract accepted foreign provenance", legacy, india, err)
		}
		var outcome string
		if err := adminPool.QueryRow(ctx, `SELECT notification.execute_india_preference_erasure($1,$2,$3,1,$4,$5)`, tenant, due, foreignChange, globalEvidence, erasurepolicy.CatalogFingerprint()).Scan(&outcome); err != nil || outcome != "BLOCKED" {
			t.Fatal("foreign approval reached owner execution", outcome, err)
		}
		if at := checkReceipt(); !at.Equal(erasedAt) {
			t.Fatal("foreign attempt changed retained receipt")
		}
	})
	// The new contracts can roll back without changing immutable owner history.
	// New code refuses readiness while its explicit India owner API is absent.
	migrate := func(owner, name, direction string) {
		t.Helper()
		raw, err := os.ReadFile("../../migrations/" + owner + "/" + name + "." + direction + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		if _, err := tx.Exec(ctx, string(raw)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	migrate("notification", "000007_india_notification_preference_erasure", "down")
	if registry.Ready(ctx) == nil {
		t.Fatal("new code accepted the legacy owner contract")
	}
	migrate("admin", "000014_india_notification_preference_erasure", "down")
	if at := checkReceipt(); !at.Equal(erasedAt) {
		t.Fatal("reversal changed retained receipt")
	}
	migrate("admin", "000014_india_notification_preference_erasure", "up")
	migrate("notification", "000007_india_notification_preference_erasure", "up")
	if registry.Ready(ctx) != nil {
		t.Fatal("upgraded India contracts unavailable")
	}
	if at := checkReceipt(); !at.Equal(erasedAt) {
		t.Fatal("upgrade changed retained receipt")
	}

}
