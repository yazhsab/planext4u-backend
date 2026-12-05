//go:build integration

package adminshell

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

func TestPostgresVendorPromotionReviewHTTPScopesAndCommitsIndependentDecision(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "VENDOR_PROMOTION_REVIEW_DATABASE_TEST_URL")
	poolFor := func(role string) *pgxpool.Pool {
		t.Helper()
		config := root.Config()
		config.MaxConns, config.MinConns = 1, 0
		config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	vendorPool, adminPool := poolFor("planext4u_transaction_runtime"), poolFor("planext4u_admin_runtime")
	var now time.Time
	if err := root.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	vendor, _ := supply.NewPostgresService(vendorPool, clock)
	admin, _ := supply.NewPostgresService(adminPool, clock)
	for _, service := range []*supply.PostgresService{vendor, admin} {
		if err := service.PromotionReviewReady(ctx); err != nil {
			t.Fatal("review authority readiness", err)
		}
	}
	vendorHandler, _ := supply.NewHandler(vendor)
	live, _ := adminpolicy.NewService(adminPool, clock)
	fallback, _ := adminops.NewPostgresDomainExecutor(adminPool, clock)
	executor, _ := adminops.NewVendorPromotionReviewExecutor(admin, live, fallback, clock)
	router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainCampaign: executor})
	ops, _ := adminops.NewPostgresService(adminPool, clock, router)
	ops.SetAuthorizer(live)

	tenant, vendorID, otherID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{vendorID, otherID} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
			VALUES($1,$2,'fixture',$1,clock_timestamp())`, id, tenant)
		for _, country := range []string{"IN", "NG"} {
			exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at)
				VALUES($1,$2,$3,$4,1,'APPROVED','Fixture vendor','SOLE_PROPRIETOR','Fixture owner',true,clock_timestamp(),clock_timestamp())`,
				uuid.NewString(), tenant, country, id)
		}
	}

	expect := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("want HTTP %d, got %d: %s", status, w.Code, w.Body.String())
		}
	}
	readPromotion := func(w *httptest.ResponseRecorder, status int) supply.Promotion {
		t.Helper()
		expect(w, status)
		var promotion supply.Promotion
		if err := json.Unmarshal(w.Body.Bytes(), &promotion); err != nil {
			t.Fatal(err)
		}
		return promotion
	}
	readPage := func(w *httptest.ResponseRecorder) supply.PromotionPage {
		t.Helper()
		expect(w, http.StatusOK)
		var page supply.PromotionPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.Items == nil {
			t.Fatal("invalid promotion page", err)
		}
		return page
	}
	vendorRequest := func(method, path, country, subject, key, revision string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.Header.Set("X-Planext4u-Tenant", tenant)
		r.Header.Set("X-Planext4u-Country", country)
		r.Header.Set("X-Planext4u-Subject", subject)
		r.Header.Set("X-Planext4u-Roles", "VENDOR")
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("If-Match", revision)
		w := httptest.NewRecorder()
		vendorHandler.ServeHTTP(w, r)
		return w
	}
	const resource = "/v1/vendor/promotions"
	createBody, _ := json.Marshal(supply.Promotion{Title: "Fixture promotion", Kind: "BOOST", Budget: supply.Money{AmountMinor: 1000, Currency: "INR"}, StartsAt: now, EndsAt: now.Add(time.Hour)})
	first := readPromotion(vendorRequest("POST", resource, "IN", vendorID, "fixture-promotion-create-one", "", createBody), http.StatusCreated)
	second := readPromotion(vendorRequest("POST", resource, "IN", vendorID, "fixture-promotion-create-two", "", createBody), http.StatusCreated)
	if first.Revision != 1 || second.Revision != 1 || first.Status != supply.PromotionDraft {
		t.Fatal("new promotions did not begin at revision 1")
	}
	p := readPage(vendorRequest("GET", resource+"?limit=1", "IN", vendorID, "", "", nil))
	if len(p.Items) != 1 || p.NextCursor != p.Items[0].ID {
		t.Fatal("invalid first page")
	}
	next := readPage(vendorRequest("GET", resource+"?limit=1&after="+p.NextCursor, "IN", vendorID, "", "", nil))
	if len(next.Items) != 1 || next.Items[0].ID == p.Items[0].ID || next.NextCursor != "" {
		t.Fatal("cursor repeated a promotion")
	}
	if rows := readPage(vendorRequest("GET", resource, "NG", vendorID, "", "", nil)); len(rows.Items) != 0 {
		t.Fatal("vendor list crossed country")
	}
	expect(vendorRequest("GET", resource+"/"+first.ID, "IN", otherID, "", "", nil), http.StatusNotFound)
	submit := func(id, key, revision string) *httptest.ResponseRecorder {
		return vendorRequest("POST", resource+"/"+id+"/submit", "IN", vendorID, key, revision, []byte("{ }"))
	}
	const key = "fixture-promotion-submit-one"
	expect(submit(first.ID, key, "2"), http.StatusConflict)
	pending := readPromotion(submit(first.ID, key, "1"), http.StatusOK)
	if pending.Status != supply.PromotionPendingReview || pending.Revision != 2 || pending.SubmittedAt == nil {
		t.Fatal("vendor submission did not advance to pending review")
	}
	expect(submit(second.ID, key, "1"), http.StatusConflict)
	readPromotion(submit(second.ID, "fixture-promotion-submit-two", "1"), http.StatusOK)

	principal := func(country string) Principal {
		return Principal{SessionID: uuid.NewString(), DisplayName: "Fixture admin", TenantID: tenant, SubjectID: uuid.NewString(), SelectedCountry: country, AllowedCountries: []string{"IN", "NG"}, Roles: []Role{RoleSuperAdmin}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
	}
	store, _ := NewMemorySessionStore(clock)
	tokenA, tokenB, tokenNG := issue(t, store, principal("IN")), issue(t, store, principal("IN")), issue(t, store, principal("NG"))
	h := &Handler{sessions: store, clock: clock, policy: live, operations: ops, allowedOrigins: map[string]bool{"https://admin.planext4u.net": true}, requireMFA: true}
	mux := http.NewServeMux()
	const queue = "/admin/api/v1/promotions/vendor-reviews"
	mux.HandleFunc("GET "+queue, h.vendorPromotionQueue(admin))
	mux.HandleFunc("POST /admin/api/v1/operations", h.submitOperation)
	mux.HandleFunc("POST /admin/api/v1/operations/{change_id}/approve", h.approveOperation)
	if v := readPage(serve(mux, "GET", queue, nil, tokenNG, "", "")); len(v.Items) != 0 {
		t.Fatal("review queue crossed country")
	}
	if v := readPage(serve(mux, "GET", queue, nil, tokenB, "", "")); len(v.Items) != 2 {
		t.Fatal("pending proposals are absent from the review queue")
	}
	post := func(path, token string, data any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(data)
		return serve(mux, "POST", path, body, token, resolveCSRF(t, store, token), "https://admin.planext4u.net")
	}
	requestDecision := func(action, id string, payload map[string]any) adminops.Change {
		t.Helper()
		result := post("/admin/api/v1/operations", tokenA, map[string]any{"domain": "CAMPAIGN", "action": action, "target_id": id, "reason": "Reviewed synthetic planning proposal", "payload": payload})
		expect(result, http.StatusCreated)
		var change adminops.Change
		if err := json.Unmarshal(result.Body.Bytes(), &change); err != nil || change.Status != adminops.StatusPending {
			t.Fatal("independent approval was not requested", err)
		}
		return change
	}
	approve := func(token string, change adminops.Change) *httptest.ResponseRecorder {
		return post("/admin/api/v1/operations/"+change.ID+"/approve", token, map[string]any{"expected_revision": change.Revision})
	}
	approval := requestDecision(adminops.ActionVendorPromotionApprove, first.ID, map[string]any{"expected_revision": 2})
	expect(approve(tokenA, approval), http.StatusConflict)
	expect(approve(tokenNG, approval), http.StatusNotFound)
	exec(`UPDATE supply.vendor_applications SET verified=false,status='REJECTED' WHERE tenant_id=$1 AND vendor_identity_id=$2 AND country='IN'`, tenant, vendorID)
	expect(approve(tokenB, approval), http.StatusForbidden)
	exec(`UPDATE supply.vendor_applications SET verified=true,status='APPROVED' WHERE tenant_id=$1 AND vendor_identity_id=$2 AND country='IN'`, tenant, vendorID)
	exec(`CREATE FUNCTION admin.test_vendor_review_audit_failure() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'fixture audit failure'; END; $$`)
	exec(`CREATE TRIGGER test_vendor_review_audit_failure BEFORE INSERT ON admin.operation_events
		FOR EACH ROW EXECUTE FUNCTION admin.test_vendor_review_audit_failure()`)
	expect(approve(tokenB, approval), http.StatusServiceUnavailable)
	value := readPromotion(vendorRequest("GET", resource+"/"+first.ID, "IN", vendorID, "", "", nil), http.StatusOK)
	if value.Status != supply.PromotionPendingReview || value.ReviewedAt != nil {
		t.Fatal("review committed despite failed approval audit")
	}
	exec(`DROP TRIGGER test_vendor_review_audit_failure ON admin.operation_events`)
	expect(approve(tokenB, approval), http.StatusOK)
	expect(approve(tokenB, approval), http.StatusOK)
	rejected := requestDecision(adminops.ActionVendorPromotionReject, second.ID, map[string]any{"expected_revision": 2, "reason_code": "NEEDS_CHANGES"})
	expect(approve(tokenB, rejected), http.StatusOK)
	for id, want := range map[string]string{first.ID: supply.PromotionReviewApproved, second.ID: supply.PromotionReviewRejected} {
		value := readPromotion(vendorRequest("GET", resource+"/"+id, "IN", vendorID, "", "", nil), http.StatusOK)
		if value.Status != want || value.Revision != 3 || value.ReviewedAt == nil || value.Impressions != 0 || value.Conversions != 0 {
			t.Fatal("review outcome is inconsistent", value)
		}
	}
	replayed := submit(first.ID, key, "1")
	if v := readPromotion(replayed, http.StatusOK); v.Status != supply.PromotionPendingReview || replayed.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("submission retry did not return its original receipt")
	}
	if _, err := vendorPool.Exec(ctx, `UPDATE supply.promotions SET reviewed_at=clock_timestamp() WHERE id=$1`, first.ID); err == nil {
		t.Fatal("vendor runtime can set reviewer fields")
	}
	exec(`UPDATE supply.vendor_applications SET verified=false,status='REJECTED' WHERE tenant_id=$1 AND vendor_identity_id=$2 AND country='IN'`, tenant, vendorID)
	expect(vendorRequest("GET", resource, "IN", vendorID, "", "", nil), http.StatusForbidden)
}
