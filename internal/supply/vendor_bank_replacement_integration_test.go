//go:build integration

package supply_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/bankverification"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

func TestPostgresVendorBankReplacementRequiresIntentAndPayoutFence(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "VENDOR_BANK_REPLACEMENT_DATABASE_TEST_URL")
	vendorPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_supply_runtime")
	adminPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	bankPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_bankverification_runtime")
	payoutPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	owner, _ := supply.NewVendorBankReplacementService(vendorPool)
	admin, _ := supply.NewVendorBankReplacementService(adminPool)
	bankRepo, _ := bankverification.NewPostgresRepository(bankPool)
	for _, ready := range []func(context.Context) error{owner.Ready, admin.Ready, bankRepo.Ready} {
		if err := ready(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const name = "Verified Vendor"
	const oldBank = "bankref_00000000000000000000000000000001"
	const alias = "opaque-beneficiary-fixture"
	const providerID = "verified-provider-session"
	const credential = "synthetic-bank-fixture-credential"
	const revision = int64(9)
	scope := supply.VendorBankReplacementScope{TenantID: uuid.NewString(), Country: "IN", VendorID: uuid.NewString()}
	other := scope
	other.VendorID = uuid.NewString()
	application := uuid.NewString()
	for _, vendor := range []string{scope.VendorID, other.VendorID} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
			VALUES($1,$2,'fixture',$1,clock_timestamp())`, vendor, scope.TenantID)
		appID := application
		if vendor != scope.VendorID {
			appID = uuid.NewString()
		}
		exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,
			bank_reference,bank_holder_name,bank_last4,bank_ifsc,bank_status,verified,created_at,updated_at)
			VALUES($1,$2,'IN',$3,$4,'APPROVED','Fixture Supply','SERVICES',$5,$6,$5,'1111','TEST0000001','VERIFIED',true,clock_timestamp(),clock_timestamp())`,
			appID, scope.TenantID, vendor, revision, name, oldBank)
	}

	var clientReference atomic.Value
	var mask atomic.Value
	mask.Store("2222")
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+credential {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		result := bankverification.Result{ProviderID: providerID, Status: "VERIFIED", NameMatched: true,
			HolderName: name, Last4: mask.Load().(string), IFSC: "TEST0000002", DestinationReference: alias, ExpiresAt: time.Now().Add(time.Hour)}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/bank-verifications":
			var input map[string]string
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input["role"] != "VENDOR" ||
				input["holder_name"] != name || r.Header.Get("Idempotency-Key") != input["client_reference"] {
				t.Error("unexpected fixture bank request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			result.ClientReference = input["client_reference"]
			clientReference.Store(result.ClientReference)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/bank-verifications/"+providerID:
			result.ClientReference = clientReference.Load().(string)
		default:
			t.Error("unexpected fixture bank route")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}))
	t.Cleanup(bridge.Close)
	base, _ := url.Parse(bridge.URL)
	provider, err := bankverification.NewHTTPProvider(bankverification.HTTPProviderConfig{
		BaseURL: base, Token: credential, ReturnURL: "https://p4u.example.test/bank-return",
		HostedHosts: []string{"hosted.example.test"}, Timeout: time.Second, Development: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	bankService, _ := bankverification.NewService(bankRepo, provider, time.Now)
	bankScope := bankverification.Scope{TenantID: scope.TenantID, Country: scope.Country, Subject: scope.VendorID, Role: "VENDOR"}
	session, err := bankService.Start(ctx, bankScope, "replacement-bank-hosted", name)
	if err != nil || session.Account == nil || session.Status != "VERIFIED" {
		t.Fatalf("hosted candidate did not verify: %+v, %v", session, err)
	}
	input := supply.VendorBankReplacementInput{ExpectedApplicationRevision: revision, ReplacementBankReference: session.Account.Reference}
	if _, err = owner.Submit(ctx, other, "foreign-vendor-replacement", input); !errors.Is(err, supply.ErrVendorBankReplacementEvidence) {
		t.Fatalf("candidate was accepted in the wrong vendor's application: %v", err)
	}
	if _, err = vendorPool.Exec(ctx, `UPDATE supply.vendor_applications SET bank_reference=$2 WHERE id=$1`, application, input.ReplacementBankReference); err == nil {
		t.Fatal("supply runtime bypassed approved-bank governance")
	}
	if _, err = adminPool.Exec(ctx, `SELECT * FROM supply.vendor_bank_replacement_requests`); err == nil {
		t.Fatal("admin runtime could read owner-internal bank evidence")
	}
	const firstKey = "vendor-replacement-intent-1"
	first, err := owner.Submit(ctx, scope, firstKey, input)
	if err != nil || first.Status != "PENDING_APPROVAL" || first.VerificationSessionID != session.ID || first.CandidateLast4 != "2222" {
		t.Fatalf("vendor's exact proposal was not recorded: %+v, %v", first, err)
	}
	if replay, err := owner.Submit(ctx, scope, firstKey, input); err != nil || replay.ID != first.ID {
		t.Fatalf("vendor submission replay changed its proposal: %+v, %v", replay, err)
	}
	changedInput := input
	changedInput.ExpectedApplicationRevision++
	if _, err = owner.Submit(ctx, scope, firstKey, changedInput); !errors.Is(err, supply.ErrConflict) {
		t.Fatalf("changed idempotent vendor proposal was accepted: %v", err)
	}
	if _, err = owner.Cancel(ctx, other, first.ID); !errors.Is(err, supply.ErrNotFound) {
		t.Fatalf("foreign vendor reached the proposal: %v", err)
	}
	if _, err = owner.Submit(ctx, scope, "vendor-replacement-parallel", input); !errors.Is(err, supply.ErrConflict) {
		t.Fatalf("second pending proposal was accepted: %v", err)
	}
	if cancelled, err := owner.Cancel(ctx, scope, first.ID); err != nil || cancelled.Status != "CANCELLED" {
		t.Fatalf("vendor could not cancel before approval: %+v, %v", cancelled, err)
	}
	proposal, err := owner.Submit(ctx, scope, "vendor-replacement-intent-2", input)
	if err != nil || proposal.ID == first.ID {
		t.Fatalf("a new explicit vendor request did not get its own identity: %+v, %v", proposal, err)
	}
	if current, err := owner.Current(ctx, scope); err != nil || current.ID != proposal.ID {
		t.Fatalf("current vendor proposal was not recoverable: %+v, %v", current, err)
	}
	review, err := admin.Review(ctx, scope.TenantID, scope.Country, proposal.ID)
	if err != nil || review.VendorID != scope.VendorID || review.CurrentLast4 != "1111" || review.CurrentApplicationRevision != revision {
		t.Fatalf("wrong masked review: %+v, %v", review, err)
	}
	if raw, err := json.Marshal(review); err != nil || strings.Contains(string(raw), input.ReplacementBankReference) ||
		strings.Contains(string(raw), alias) || strings.Contains(string(raw), providerID) {
		t.Fatal("review returned provider or bank identifiers")
	}
	if _, err = admin.Review(ctx, uuid.NewString(), scope.Country, proposal.ID); !errors.Is(err, supply.ErrNotFound) {
		t.Fatalf("foreign tenant saw review metadata: %v", err)
	}

	request := supply.VendorBankReplacementRequest{
		TenantID: scope.TenantID, Country: scope.Country, VendorID: scope.VendorID,
		ChangeID: "change-" + strings.Repeat("a", 64), ProposalID: proposal.ID,
		RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), ExpectedApplicationRevision: revision,
	}
	allow := func(context.Context, pgx.Tx) error { return nil }
	finalize := func(ctx context.Context, tx pgx.Tx) error {
		const correlation = "vendor-bank-fixture-approval"
		command, err := json.Marshal(map[string]any{"domain": "POLICY", "action": "REPLACE_VENDOR_BANK_DESTINATION",
			"target_id": request.VendorID, "correlation_id": correlation, "payload": map[string]any{
				"expected_application_revision": revision, "proposal_id": proposal.ID}})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
			VALUES($1,2,$2,$3,$4,'HIGH','EXECUTED',$5,$6,clock_timestamp(),clock_timestamp())`,
			request.ChangeID, scope.TenantID, scope.Country, command, request.RequestedBy, request.ApprovedBy)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
			VALUES($1,$2,$3,'POLICY.REPLACE_VENDOR_BANK_DESTINATION',$4,'SUCCEEDED','FOUR_EYES_APPROVED',$5,clock_timestamp())`,
			scope.TenantID, scope.Country, request.ApprovedBy, scope.VendorID, correlation)
		return err
	}
	assertUnchanged := func() {
		t.Helper()
		var bankRef string
		var applicationRevision int64
		var approvals int
		err := root.QueryRow(ctx, `SELECT bank_reference,revision,
			(SELECT count(*) FROM admin.changes WHERE id=$2) FROM supply.vendor_applications WHERE id=$1`,
			application, request.ChangeID).Scan(&bankRef, &applicationRevision, &approvals)
		if err != nil || bankRef != oldBank || applicationRevision != revision || approvals != 0 {
			t.Fatalf("failed approval changed the vendor's destination or committed its audit: %d %d %v", applicationRevision, approvals, err)
		}
	}
	if _, err = admin.Apply(ctx, request, allow, allow); !errors.Is(err, supply.ErrForbidden) {
		t.Fatalf("missing exact admin approval proof was accepted: %v", err)
	}
	assertUnchanged()
	exec(`UPDATE bankverification.sessions SET updated_at=clock_timestamp()-interval '16 minutes' WHERE id=$1`, session.ID)
	if _, err = admin.Apply(ctx, request, allow, finalize); !errors.Is(err, supply.ErrVendorBankReplacementEvidence) {
		t.Fatalf("stale hosted proof was accepted: %v", err)
	}
	assertUnchanged()
	mask.Store("3333")
	if _, err = bankService.Refresh(ctx, bankScope, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = admin.Apply(ctx, request, allow, finalize); !errors.Is(err, supply.ErrVendorBankReplacementEvidence) {
		t.Fatalf("changed hosted proof was accepted after review: %v", err)
	}
	assertUnchanged()
	mask.Store("2222")
	if _, err = bankService.Refresh(ctx, bankScope, session.ID); err != nil {
		t.Fatal(err)
	}

	// A concurrent payout admission with the existing tenant and account
	// fences must become visible before an approval can move the destination.
	worker, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Rollback(ctx)
	if _, err = worker.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0)),pg_advisory_xact_lock(hashtextextended($2,0))`,
		"commercialgeo:"+scope.TenantID, "settlement:"+scope.TenantID+":"+scope.Country+":"+scope.VendorID); err != nil {
		t.Fatal(err)
	}
	payoutID := uuid.NewString()
	if _, err = worker.Exec(ctx, `INSERT INTO fulfillment.payouts(id,tenant_id,country,account_identity_id,revision,amount_minor,currency,status,entry_ids,created_at,updated_at)
		VALUES($1,$2,'IN',$3,1,500,'INR','UNKNOWN','{}',clock_timestamp(),clock_timestamp())`, payoutID, scope.TenantID, scope.VendorID); err != nil {
		t.Fatal(err)
	}
	if _, err = worker.Exec(ctx, `INSERT INTO fulfillment.settlement_payout_transfers(
		payout_id,tenant_id,country,account_identity_id,application_role,amount_minor,currency,bank_reference,verification_id,
		provider_verification_id,destination_reference,expected_holder_name,funding_fingerprint,status,next_attempt_at,created_at,updated_at)
		VALUES($1,$2,'IN',$3,'VENDOR',500,'INR',$4,$5,'prior-proof','prior-beneficiary',$6,$7,'UNKNOWN',clock_timestamp(),clock_timestamp(),clock_timestamp())`,
		payoutID, scope.TenantID, scope.VendorID, oldBank, uuid.NewString(), name, strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	approvalReady := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		_, err := admin.Apply(ctx, request, allow, func(ctx context.Context, tx pgx.Tx) error {
			err := finalize(ctx, tx)
			close(approvalReady)
			return err
		})
		finished <- err
	}()
	select {
	case <-approvalReady:
	case err := <-finished:
		t.Fatalf("approval failed before reaching the payout fence: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-finished:
		t.Fatalf("approval bypassed payout admission lock: %v", err)
	case <-time.After(75 * time.Millisecond):
	}
	if err = worker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-finished; !errors.Is(err, supply.ErrVendorBankReplacementBlocked) {
		t.Fatalf("an unsettled payout did not prevent bank replacement: %v", err)
	}
	assertUnchanged()
	exec(`UPDATE fulfillment.settlement_payout_transfers SET status='FAILED' WHERE payout_id=$1`, payoutID)
	exec(`UPDATE fulfillment.payouts SET status='FAILED' WHERE id=$1`, payoutID)
	fallback, _ := adminops.NewPostgresDomainExecutor(adminPool, time.Now)
	operations, _ := adminops.NewPostgresService(adminPool, time.Now, fallback)
	policy, _ := adminpolicy.NewService(adminPool, time.Now)
	operations.SetAuthorizer(policy)
	if err = operations.EnableVendorBankReplacement(admin, policy); err != nil {
		t.Fatal(err)
	}
	principal := func(id string) adminops.Principal {
		return adminops.Principal{TenantID: scope.TenantID, Country: scope.Country, SubjectID: id,
			Roles: []string{"SUPER_ADMIN"}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: time.Now().UTC()}
	}
	requester, approver := principal(request.RequestedBy), principal(request.ApprovedBy)
	command := adminops.Command{Domain: adminops.DomainPolicy, Action: adminops.ActionReplaceVendorBank, TargetID: scope.VendorID,
		Reason: "Review the vendor's exact verified bank request", CorrelationID: "vendor-bank-owner-integration",
		Payload: map[string]any{"expected_application_revision": revision, "proposal_id": proposal.ID}}
	if _, err = operations.Submit(requester, command); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatalf("unmanaged administrator could request a bank replacement: %v", err)
	}
	for _, subject := range []string{requester.SubjectID, approver.SubjectID} {
		exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
			VALUES($1,'IN',$2,ARRAY['SUPER_ADMIN'],1,clock_timestamp())`, scope.TenantID, subject)
	}
	change, err := operations.Submit(requester, command)
	if err != nil || change.Status != adminops.StatusPending || change.Risk != adminops.RiskHigh || len(change.ID) != 71 {
		t.Fatalf("admin wrapper did not require independent approval: %+v, %v", change, err)
	}
	if _, err = operations.Approve(requester, change.ID, change.Revision); !errors.Is(err, adminops.ErrFourEyesRequired) {
		t.Fatalf("the requesting administrator could approve: %v", err)
	}
	applied, err := operations.Approve(approver, change.ID, change.Revision)
	if err != nil || applied.Status != adminops.StatusExecuted || applied.ApprovedBy != approver.SubjectID {
		t.Fatalf("authorized bank replacement failed: %+v, %v", applied, err)
	}
	replay, err := operations.Approve(approver, change.ID, change.Revision)
	if err != nil || replay.ID != applied.ID || replay.Revision != applied.Revision {
		t.Fatalf("exact approval retry changed the result: %+v, %v", replay, err)
	}
	if current, err := owner.Current(ctx, scope); err != nil || current.Status != "APPLIED" || current.AppliedApplicationRevision != revision+1 {
		t.Fatalf("vendor's view missed the committed approval: %+v, %v", current, err)
	}
	var newBank, newDestination, frozenBank, frozenDestination string
	if err = payoutPool.QueryRow(ctx, `SELECT p.bank_reference,d.destination_reference FROM supply.settlement_vendor_payees p
		JOIN bankverification.settlement_destinations d ON d.tenant_id=p.tenant_id AND d.country=p.country
			AND d.subject_id=p.vendor_identity_id AND d.reference=p.bank_reference AND d.application_role='VENDOR'
		WHERE p.tenant_id=$1 AND p.country='IN' AND p.vendor_identity_id=$2`, scope.TenantID, scope.VendorID).Scan(&newBank, &newDestination); err != nil ||
		newBank != input.ReplacementBankReference || newDestination != alias {
		t.Fatalf("new payout admission cannot use the newly approved scoped destination: %v", err)
	}
	if err = payoutPool.QueryRow(ctx, `SELECT bank_reference,destination_reference FROM fulfillment.settlement_payout_transfers WHERE payout_id=$1`,
		payoutID).Scan(&frozenBank, &frozenDestination); err != nil || frozenBank != oldBank || frozenDestination != "prior-beneficiary" {
		t.Fatalf("replacement redirected a frozen payout: %v", err)
	}
}
