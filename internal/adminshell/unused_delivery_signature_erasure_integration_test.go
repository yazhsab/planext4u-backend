//go:build integration

package adminshell

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresUnusedDeliverySignatureAdminAuthorityIsSeparate(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "UNUSED_DELIVERY_SIGNATURE_ADMIN_DATABASE_TEST_URL")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	mediaOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_owner")
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	tenant, rider, evidence := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	actor := func() Principal {
		p := Principal{SessionID: uuid.NewString(), TenantID: tenant, SubjectID: uuid.NewString(),
			SelectedCountry: "IN", AllowedCountries: []string{"IN"}, Roles: []Role{RoleSuperAdmin},
			AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
		exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
			VALUES($1,'IN',$2,$3,1,clock_timestamp())`, tenant, p.SubjectID, []string{adminpolicy.SuperAdmin})
		return p
	}
	requester, approver := actor(), actor()
	policy, _ := adminpolicy.NewService(admin, clock)
	policy.SetErasureRegistryEnabled(true)
	policy.SetCountryErasureEnabled(false, true)
	policy.SetReadyIdentityDocumentErasureEnabled(true)
	registry, _ := erasurepolicy.NewService(admin)
	fallback, _ := adminops.NewPostgresDomainExecutor(admin, clock)
	executor, _ := adminops.NewErasureExecutor(registry, policy, fallback, true, clock)
	operations, _ := adminops.NewPostgresService(admin, clock, executor)
	operations.SetAuthorizer(policy)
	cmd := adminops.Command{Domain: adminops.DomainPolicy, Action: erasurepolicy.EraseUnusedDeliverySignatures,
		TargetID: rider, CorrelationID: "signature-erasure-" + uuid.NewString(), Reason: "Synthetic approval proof for unused signature originals",
		Payload: map[string]any{"jurisdiction": "IN", "expected_revision": 2, "evidence_id": evidence}}
	propose := func(c adminops.Command) (adminops.Change, error) {
		return operations.Submit(operationPrincipal(requester, nil), c)
	}
	if _, err := propose(cmd); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatalf("ready document enablement must not grant the signature action: %v", err)
	}
	policy.SetUnusedDeliverySignatureErasureEnabled(true)
	wrongTarget := cmd
	wrongTarget.TargetID = "00000000-0000-0000-0000-000000000000"
	if _, err := propose(wrongTarget); !errors.Is(err, adminops.ErrInvalidRequest) {
		t.Fatalf("noncanonical rider admitted: %v", err)
	}
	wrongScope := cmd
	wrongScope.Payload = map[string]any{"jurisdiction": "NG", "expected_revision": 2, "evidence_id": evidence}
	if _, err := propose(wrongScope); !errors.Is(err, adminops.ErrInvalidRequest) {
		t.Fatalf("foreign policy scope admitted: %v", err)
	}
	pending, err := propose(cmd)
	if err != nil || pending.Status != adminops.StatusPending || pending.Risk != adminops.RiskHigh {
		t.Fatalf("submit signature approval: %s, %s, %v", pending.Status, pending.Risk, err)
	}
	if replay, err := propose(cmd); err != nil || replay.ID != pending.ID || replay.Revision != pending.Revision {
		t.Fatalf("exact proposal replay changed identity: %s, %v", replay.ID, err)
	}
	if _, err = operations.Approve(operationPrincipal(requester, nil), pending.ID, pending.Revision); !errors.Is(err, adminops.ErrFourEyesRequired) {
		t.Fatalf("requester self-approval admitted: %v", err)
	}
	const authority = `SELECT admin.unused_delivery_signature_erasure_approved($1,$2,$3,$4,$5,$6)`
	assertProof := func(expected bool, tenant, country, subject string, revision int64, evidence string) {
		t.Helper()
		var actual bool
		if err := mediaOwner.QueryRow(ctx, authority, tenant, country, subject, pending.ID, revision, evidence).Scan(&actual); err != nil || actual != expected {
			t.Fatalf("approval proof got %t want %t: %v", actual, expected, err)
		}
	}
	assertProof(false, tenant, "IN", rider, 2, evidence)
	// Seed each approval handoff state independently of the Media job owner.
	exec(`UPDATE admin.changes SET status='EXECUTED',approved_by=$2,revision=revision+1,updated_at=clock_timestamp() WHERE id=$1`, pending.ID, approver.SubjectID)
	assertProof(false, tenant, "IN", rider, 2, evidence)
	addEvent := func(actor, action, correlation string) {
		exec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
			VALUES($1,'IN',$2,$3,$4,'SUCCEEDED','FOUR_EYES_APPROVED',$5,clock_timestamp())`, tenant, actor, "POLICY."+action, rider, correlation)
	}
	addEvent(approver.SubjectID, erasurepolicy.EraseReadyIdentityDocuments, cmd.CorrelationID)
	addEvent(approver.SubjectID, cmd.Action, "different-signature-correlation")
	addEvent(requester.SubjectID, cmd.Action, cmd.CorrelationID)
	assertProof(false, tenant, "IN", rider, 2, evidence)
	addEvent(approver.SubjectID, cmd.Action, cmd.CorrelationID)
	assertProof(true, tenant, "IN", rider, 2, evidence)
	assertProof(false, uuid.NewString(), "IN", rider, 2, evidence)
	assertProof(false, tenant, "NG", rider, 2, evidence)
	assertProof(false, tenant, "IN", uuid.NewString(), 2, evidence)
	assertProof(false, tenant, "IN", rider, 1, evidence)
	assertProof(false, tenant, "IN", rider, 2, uuid.NewString())
	var sibling bool
	if err = mediaOwner.QueryRow(ctx, `SELECT admin.ready_identity_document_erasure_approved($1,'IN',$2,$3,2,$4)`, tenant, rider, pending.ID, evidence).Scan(&sibling); err != nil || sibling {
		t.Fatalf("signature approval widened to ready identity documents: %t, %v", sibling, err)
	}
	var denied *pgconn.PgError
	if err = admin.QueryRow(ctx, authority, tenant, "IN", rider, pending.ID, 2, evidence).Scan(&sibling); !errors.As(err, &denied) || denied.Code != "42501" {
		t.Fatalf("Admin runtime unexpectedly has Media owner proof access: %v", err)
	}
}
