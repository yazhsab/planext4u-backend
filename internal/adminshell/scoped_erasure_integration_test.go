//go:build integration

package adminshell

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/checkout"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func TestPostgresScopedErasureApprovalAndPrivateMediaStatus(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "SCOPED_ERASURE_ADMIN_DATABASE_TEST_URL")
	adminPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	mediaPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_runtime")
	transactionPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	older := now.Add(-10 * 24 * time.Hour)
	tenant, subject, evidence := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	actor := func(tenant, country string, managed bool) Principal {
		t.Helper()
		p := Principal{SessionID: uuid.NewString(), DisplayName: "Synthetic erasure administrator", TenantID: tenant,
			SubjectID: uuid.NewString(), SelectedCountry: country, AllowedCountries: []string{"IN", "NG"},
			Roles: []Role{RoleSuperAdmin}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
		if managed {
			exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
				VALUES($1,$2,$3,$4,1,clock_timestamp())`, tenant, country, p.SubjectID, []string{adminpolicy.SuperAdmin})
		}
		return p
	}
	requester, approver := actor(tenant, "IN", true), actor(tenant, "IN", true)
	registry, _ := erasurepolicy.NewService(adminPool)
	policy, _ := adminpolicy.NewService(adminPool, clock)
	policy.SetErasureRegistryEnabled(true)
	fallback, _ := adminops.NewPostgresDomainExecutor(adminPool, clock)
	executor, _ := adminops.NewErasureExecutor(registry, policy, fallback, true, clock)
	router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainPolicy: executor})
	ops, _ := adminops.NewPostgresService(adminPool, clock, router)
	ops.SetAuthorizer(policy)
	command := func(action, target string, payload map[string]any) adminops.Command {
		return adminops.Command{Domain: adminops.DomainPolicy, Action: action, TargetID: target,
			CorrelationID: "scoped-" + uuid.NewString(), Reason: "Synthetic approved country erasure test", Payload: payload}
	}
	apply := func(cmd adminops.Command) adminops.Change {
		t.Helper()
		pending, err := ops.Submit(operationPrincipal(requester, nil), cmd)
		if err != nil || pending.Status != adminops.StatusPending {
			t.Fatalf("submit %s: %v", cmd.Action, err)
		}
		approved, err := ops.Approve(operationPrincipal(approver, nil), pending.ID, pending.Revision)
		if err != nil || approved.Status != adminops.StatusExecuted {
			t.Fatalf("approve %s: %v", cmd.Action, err)
		}
		return approved
	}
	apply(command(erasurepolicy.RegisterEvidence, evidence, map[string]any{"jurisdiction": "IN", "expected_revision": 0, "reference": uuid.NewString(), "sha256": strings.Repeat("a", 64)}))
	days := 2
	rules := []erasurepolicy.Rule{
		{FieldID: erasurepolicy.SavedAddressesField, Trigger: "EFFECTIVE_ACCOUNT_DELETION", Decision: "ERASE"},
		{FieldID: erasurepolicy.PrivateMediaField, Trigger: "EFFECTIVE_ACCOUNT_DELETION", Decision: "ERASE", RetentionDays: &days},
	}
	publish := command(erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, map[string]any{"jurisdiction": "IN", "expected_revision": 0, "evidence_id": evidence, "catalog_fingerprint": erasurepolicy.CatalogFingerprint(), "rules": rules})
	if _, err := ops.Submit(operationPrincipal(requester, nil), publish); !errors.Is(err, adminops.ErrInvalidRequest) {
		t.Fatalf("missing retention admitted: %v", err)
	}
	rules[0].RetentionDays = &days
	apply(publish)
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'synthetic',$1,$3)`, subject, tenant, older)
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at) VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), subject, older, now.Add(-time.Hour))
	store, _ := checkout.NewPostgresStore(transactionPool, func() time.Time { return older })
	scope := checkout.Scope{TenantID: tenant, Country: "IN", CustomerID: subject}
	address, _, err := store.CreateAddress(scope, "synthetic-scoped-address", "synthetic-address-request", checkout.Address{
		Label: "Synthetic", Line1: "Private fixture", Locality: "Fixture city", PostalCode: "600001", Latitude: 13.1, Longitude: 80.2,
	})
	if err != nil {
		t.Fatal(err)
	}
	repository, _ := media.NewPostgresRepository(mediaPool)
	assetID := uuid.NewString()
	if err = repository.Create(ctx, media.Asset{ID: assetID, TenantID: tenant, Country: "IN", OwnerID: subject,
		ObjectKey: "tenants/" + tenant + "/owners/" + subject + "/media/" + assetID, Purpose: media.PurposeIdentityDocument,
		ContentType: "image/png", SizeBytes: 32, SHA256: strings.Repeat("b", 64), State: media.StatePendingUpload,
		CreatedAt: older, UploadExpiresAt: older.Add(time.Hour), Version: 1}); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"jurisdiction": "IN", "expected_revision": 1, "evidence_id": evidence}
	mediaCommand := command(erasurepolicy.ErasePrivateMediaVersions, subject, payload)
	if _, err = ops.Submit(operationPrincipal(requester, nil), mediaCommand); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatalf("disabled media erasure admitted: %v", err)
	}
	registry.SetCountryErasureEnabled(true, true)
	policy.SetCountryErasureEnabled(true, true)
	if err = registry.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	addressChange := apply(command(erasurepolicy.EraseSavedAddresses, subject, payload))
	if _, found, err := store.Address(scope, address.ID); found || err != nil {
		t.Fatalf("eligible saved address remained visible: %t, %v", found, err)
	}
	historicalSubject, orderID, paymentID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'synthetic',$1,$3)`, historicalSubject, tenant, older)
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at) VALUES($1,$2,'SCHEDULED',$3,$4)`,
		uuid.NewString(), historicalSubject, older, now.Add(-time.Hour))
	historicalScope := checkout.Scope{TenantID: tenant, Country: "IN", CustomerID: historicalSubject}
	historicalAddress, _, err := store.CreateAddress(historicalScope, "synthetic-historical-address", "synthetic-address-request", checkout.Address{
		Label: "Synthetic", Line1: "Private historical fixture", Locality: "Fixture city", PostalCode: "600001", Latitude: 13.1, Longitude: 80.2,
	})
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO ordering.orders(id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,allowed_actions,created_at,updated_at)
		VALUES($1,$2,'IN',$3,2,'COMPLETED',jsonb_build_object('payment_id',$4::text,'address',jsonb_build_object('address_id',$5::text)),'{}',$6,$6)`,
		orderID, tenant, historicalSubject, paymentID, historicalAddress.ID, older)
	exec(`INSERT INTO ordering.timeline_events(order_id,status,actor,created_at) VALUES($1,'COMPLETED','SYSTEM',$2)`, orderID, older)
	exec(`INSERT INTO ordering.delivery_proofs(order_id,policy_version,otp_verified,signed_at) VALUES($1,'v1',true,$2)`, orderID, older)
	// A completed order and delivery proof alone cannot establish the exact
	// purchase, funding and acknowledged-delivery closure required for erasure.
	historicalChange, err := ops.Submit(operationPrincipal(requester, nil), command(erasurepolicy.EraseSavedAddresses, historicalSubject, payload))
	if err != nil || historicalChange.Status != adminops.StatusPending {
		t.Fatalf("submit incomplete historical erasure: %v", err)
	}
	if _, err = ops.Approve(operationPrincipal(approver, nil), historicalChange.ID, historicalChange.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
		t.Fatalf("incomplete historical erasure was not blocked: %v", err)
	}
	if _, found, err := store.Address(historicalScope, historicalAddress.ID); !found || err != nil {
		t.Fatalf("blocked historical address disappeared: %t, %v", found, err)
	}
	var historicalStatus string
	var historicalReceipts, historicalEvents int
	if err = root.QueryRow(ctx, `SELECT status,
		(SELECT count(*) FROM commerce.saved_address_erasure_receipts WHERE change_id=$1),
		(SELECT count(*) FROM admin.operation_events WHERE tenant_id=$2 AND correlation_id=$3
			AND action='POLICY.ERASE_SAVED_ADDRESSES' AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED')
		FROM admin.changes WHERE id=$1`, historicalChange.ID, tenant, historicalChange.Command.CorrelationID).
		Scan(&historicalStatus, &historicalReceipts, &historicalEvents); err != nil || historicalStatus != string(adminops.StatusPending) || historicalReceipts != 0 || historicalEvents != 0 {
		t.Fatalf("blocked historical erasure committed approval: status %q, receipts %d, events %d, error %v", historicalStatus, historicalReceipts, historicalEvents, err)
	}
	var retainedAddressID string
	if err := root.QueryRow(ctx, `SELECT checkout_snapshot #>> '{address,address_id}' FROM ordering.orders WHERE id=$1`, orderID).
		Scan(&retainedAddressID); err != nil || retainedAddressID != historicalAddress.ID {
		t.Fatalf("purchase evidence changed: %v", err)
	}
	approved := apply(mediaCommand)
	sessions, _ := NewMemorySessionStore(clock)
	handler := &Handler{sessions: sessions, clock: clock, policy: policy, erasureRead: policy, erasureRegistry: registry, requireMFA: true}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/v1/policies/data-erasure/media-jobs/{change_id}", handler.privateMediaErasureStatus)
	mux.HandleFunc("GET /admin/api/v1/policies/data-erasure/address-receipts/{change_id}", handler.savedAddressErasureStatus)
	check := func(p Principal, path string, code int, status string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/admin/api/v1/policies/data-erasure/"+path, nil)
		request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: issue(t, sessions, p)})
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != code || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("erasure status returned %d instead of %d: %s", response.Code, code, response.Body)
		}
		if code == http.StatusOK && strings.TrimSpace(response.Body.String()) != `{"status":"`+status+`"}` {
			t.Fatalf("erasure status did not match the owner: %s", response.Body)
		}
	}
	crossCountry := actor(tenant, "NG", true)
	crossTenant := actor(uuid.NewString(), "IN", true)
	unmanaged := actor(tenant, "IN", false)
	for path, status := range map[string]string{
		"media-jobs/" + approved.ID:            "QUEUED",
		"address-receipts/" + addressChange.ID: "ERASED",
	} {
		check(approver, path, http.StatusOK, status)
		check(crossCountry, path, http.StatusNotFound, "")
		check(crossTenant, path, http.StatusNotFound, "")
		check(unmanaged, path, http.StatusForbidden, "")
		check(approver, path+"?country=NG", http.StatusUnprocessableEntity, "")
	}
	check(approver, "address-receipts/"+historicalChange.ID, http.StatusNotFound, "")
	check(approver, "address-receipts/"+approved.ID, http.StatusNotFound, "")
}
