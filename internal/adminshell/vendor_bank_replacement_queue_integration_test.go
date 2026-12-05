//go:build integration

package adminshell

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

func TestPostgresVendorBankReplacementQueueIsScopedAndStable(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "VENDOR_BANK_REPLACEMENT_DATABASE_TEST_URL")
	adminPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	vendorPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_supply_runtime")
	owner, _ := supply.NewVendorBankReplacementService(adminPool)
	vendorOwner, _ := supply.NewVendorBankReplacementService(vendorPool)
	policy, _ := adminpolicy.NewService(adminPool, func() time.Time { return testNow })
	if err := owner.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	tenant, otherTenant, adminID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	bind := func(tenant, country, actor, role string) {
		t.Helper()
		exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
			VALUES ($1,$2,$3,ARRAY[$4]::text[],1,clock_timestamp())`, tenant, country, actor, role)
	}
	bind(tenant, "IN", adminID, "SUPER_ADMIN")
	bind(tenant, "NG", adminID, "SUPER_ADMIN")
	bind(otherTenant, "IN", adminID, "SUPER_ADMIN")
	cfg, sessions, _, _ := vendorBankBoundaryConfig(t, false, nil)
	cfg.Policy, cfg.VendorBankReplacements = policy, owner
	h, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/admin/api/v1/vendor-bank-replacement-requests"
	token := vendorBankBoundarySessionForActor(t, sessions, tenant, "IN", adminID)
	foreign := vendorBankBoundarySessionForActor(t, sessions, otherTenant, "IN", adminID)
	ng := vendorBankBoundarySessionForActor(t, sessions, tenant, "NG", adminID)
	unmanaged := vendorBankBoundarySessionForActor(t, sessions, tenant, "IN", uuid.NewString())
	request := func(path, token string) (vendorBankReplacementReviewPageResponse, string) {
		t.Helper()
		res := serve(h, http.MethodGet, path, nil, token, "", "")
		var page vendorBankReplacementReviewPageResponse
		if res.Code != http.StatusOK || res.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(res.Body.Bytes(), &page) != nil {
			t.Fatalf("queue request failed: HTTP %d %s", res.Code, res.Body.String())
		}
		return page, res.Body.String()
	}
	assertStatusAndCode(t, serve(h, http.MethodGet, path, nil, "", "", ""), 401, "ADMIN_AUTHENTICATION_REQUIRED")
	assertStatusAndCode(t, serve(h, http.MethodGet, path, nil, unmanaged, "", ""), 403, "ADMIN_PERMISSION_FORBIDDEN")
	assertStatusAndCode(t, serve(h, http.MethodGet, path, nil, ng, "", ""), 404, "VENDOR_BANK_REPLACEMENT_NOT_FOUND")
	if empty, _ := request(path, token); empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor != "" {
		t.Fatalf("invalid empty queue: %+v", empty)
	}

	makeProposal := func(tenant, id, status string, created time.Time, last4 string) string {
		t.Helper()
		vendor := uuid.NewString()
		exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at)
			VALUES ($1,$2,'IN',$3,8,'APPROVED','Fixture Vendor','SERVICES','Fixture Holder',true,$4,$4)`, uuid.NewString(), tenant, vendor, created)
		var changeID, appliedRevision any
		if status == "APPLIED" {
			changeID, appliedRevision = "change-queue-fixture-"+id, 8
		}
		exec(`INSERT INTO supply.vendor_bank_replacement_requests(
			id,tenant_id,country,vendor_id,expected_application_revision,replacement_bank_reference,verification_session_id,
			evidence_binding_sha256,current_last4,candidate_last4,status,created_at,updated_at,applied_change_id,applied_application_revision)
			VALUES ($1,$2,'IN',$3,7,$4,$5,$6,'1234',$7,$8,$9,$9,$10,$11)`, id, tenant, vendor,
			"bankref_"+strings.ReplaceAll(uuid.NewString(), "-", ""), uuid.NewString(), strings.Repeat("a", 64),
			last4, status, created, changeID, appliedRevision)
		return vendor
	}
	const (
		newest  = "90000000-0000-4000-8000-000000000001"
		tieHigh = "80000000-0000-4000-8000-000000000002"
		tieLow  = "80000000-0000-4000-8000-000000000001"
	)
	firstVendor := makeProposal(tenant, newest, "PENDING_APPROVAL", testNow, "4321")
	cursorVendor := makeProposal(tenant, tieHigh, "PENDING_APPROVAL", testNow.Add(-time.Minute), "2345")
	makeProposal(tenant, tieLow, "PENDING_APPROVAL", testNow.Add(-time.Minute), "3456")
	makeProposal(tenant, uuid.NewString(), "APPLIED", testNow.Add(time.Minute), "4567")
	makeProposal(tenant, uuid.NewString(), "CANCELLED", testNow.Add(2*time.Minute), "5678")
	otherProposal := uuid.NewString()
	makeProposal(otherTenant, otherProposal, "PENDING_APPROVAL", testNow.Add(3*time.Minute), "6789")

	page, raw := request(path+"?limit=2", token)
	if len(page.Items) != 2 || page.Items[0].ID != newest || page.Items[0].VendorID != firstVendor ||
		page.Items[0].CandidateLast4 != "4321" || page.Items[0].CurrentLast4 != "1234" ||
		page.Items[0].ExpectedApplicationRevision != 7 || page.Items[0].CurrentApplicationRevision != 8 ||
		page.Items[0].Status != "PENDING_APPROVAL" || page.Items[1].ID != tieHigh || page.NextCursor != tieHigh {
		t.Fatalf("unexpected pending-only first page: %+v", page)
	}
	var projection string
	if err = adminPool.QueryRow(ctx, `SELECT supply.pending_vendor_bank_replacements($1,'IN',NULL,3)::text`, tenant).Scan(&projection); err != nil {
		t.Fatal(err)
	}
	for _, restricted := range []string{"verification_session_id", "replacement_bank_reference", "destination_reference", "evidence_binding_sha256", "holder_name", "bank_ifsc", otherProposal} {
		if strings.Contains(raw, restricted) || strings.Contains(projection, restricted) {
			t.Fatalf("queue disclosed %s", restricted)
		}
	}

	if _, err = vendorOwner.Cancel(ctx, supply.VendorBankReplacementScope{TenantID: tenant, Country: "IN", VendorID: cursorVendor}, tieHigh); err != nil {
		t.Fatal(err)
	}
	makeProposal(tenant, uuid.NewString(), "PENDING_APPROVAL", testNow.Add(4*time.Minute), "7890")
	next, _ := request(path+"?limit=2&cursor="+page.NextCursor, token)
	if len(next.Items) != 1 || next.Items[0].ID != tieLow || next.NextCursor != "" {
		t.Fatalf("cancelling the anchor or adding newer rows changed the older page: %+v", next)
	}
	foreignPage, _ := request(path, foreign)
	if len(foreignPage.Items) != 1 || foreignPage.Items[0].ID != otherProposal {
		t.Fatalf("queue leaked another tenant's proposal: %+v", foreignPage)
	}
	for _, query := range []string{
		"cursor=" + otherProposal, "cursor=" + uuid.NewString(), "cursor=", "cursor=80000000-0000-4000-8000-00000000000A",
		"cursor=" + tieHigh + "&cursor=" + tieHigh, "limit=0", "limit=51", "limit=01", "limit=2&limit=2", "country=IN",
	} {
		assertStatusAndCode(t, serve(h, http.MethodGet, path+"?"+query, nil, token, "", ""), 422, "VENDOR_BANK_REPLACEMENT_QUEUE_INVALID")
	}
	if r := serve(h, http.MethodPost, path, nil, token, resolveCSRF(t, sessions, token), "https://admin.planext4u.net"); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("write method reached the queue: HTTP %d", r.Code)
	}

	if _, err = adminPool.Exec(ctx, `SELECT * FROM supply.vendor_bank_replacement_requests`); err == nil {
		t.Fatal("admin gained raw proposal access")
	}
	if _, err = vendorPool.Exec(ctx, `SELECT supply.pending_vendor_bank_replacements($1,'IN',NULL,1)`, tenant); err == nil {
		t.Fatal("vendor runtime could use the administrative queue function")
	}
	// Even a caller that passed an earlier HTTP access check must use the
	// current managed policy in the owner's read-only transaction.
	exec(`UPDATE configuration.admin_role_bindings SET roles='{}',revision=2 WHERE tenant_id=$1 AND country='IN' AND subject_id=$2`, tenant, adminID)
	_, err = owner.ListPending(ctx, tenant, "IN", "", 1, func(ctx context.Context, tx pgx.Tx) error {
		return policy.AuthorizeVendorBankReplacementQueue(ctx, tx, adminops.Principal{
			TenantID: tenant, Country: "IN", SubjectID: adminID, Roles: []string{"SUPER_ADMIN"},
		})
	})
	if !errors.Is(err, adminops.ErrForbidden) {
		t.Fatalf("revoked managed permission survived owner query guard: %v", err)
	}
}

func vendorBankBoundarySessionForActor(t *testing.T, store *MemorySessionStore, tenant, country, actor string) string {
	t.Helper()
	p := testPrincipal(RoleSuperAdmin)
	p.TenantID, p.SubjectID, p.SelectedCountry, p.AllowedCountries = tenant, actor, country, []string{"IN", "NG"}
	p.AuthenticatedAt = testNow.Add(-time.Minute)
	return issue(t, store, p)
}
