//go:build integration

package adminshell

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresVendorBoostRatePublicationHTTPIsScopedAndAtomic(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "VENDOR_BOOST_RATE_DATABASE_TEST_URL")
	poolFor := func(role string) *pgxpool.Pool {
		t.Helper()
		cfg := root.Config()
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	admin, vendor := poolFor("planext4u_admin_runtime"), poolFor("planext4u_supply_runtime")
	transaction := poolFor("planext4u_transaction_runtime")
	reader, err := NewPostgresVendorBoostRateReader(admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Ready(ctx); err != nil {
		t.Fatal("rate head readiness", err)
	}
	for _, other := range []*pgxpool.Pool{vendor, transaction} {
		unprivileged, err := NewPostgresVendorBoostRateReader(other)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := unprivileged.Head(ctx, uuid.NewString(), "IN", "FIXTURE_DISCOVERY", 3600); err == nil {
			t.Fatal("non-administrator runtime can read the scoped rate head")
		}
	}
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM supply.boost_placement_rate_cards").Scan(new(int)); err == nil {
		t.Fatal("administrator runtime can read the entire owner rate table")
	}
	policy, _ := adminpolicy.NewService(admin, time.Now)
	fallback, _ := adminops.NewPostgresDomainExecutor(admin, time.Now)
	ops, _ := adminops.NewPostgresService(admin, time.Now, fallback)
	ops.SetAuthorizer(policy)
	if err := ops.VendorBoostRatesReady(ctx); err != nil {
		t.Fatal("rate publication readiness", err)
	}
	for _, pool := range []*pgxpool.Pool{admin, vendor} {
		if _, err := pool.Exec(ctx, `DELETE FROM supply.boost_placement_rate_cards`); err == nil {
			t.Fatal("runtime can write directly to owner rates")
		}
	}
	const publish = `SELECT supply.publish_approved_vendor_boost_rate($1,$2,$3,$4,$5,$6)`
	tenant, requester, approver := uuid.NewString(), uuid.NewString(), uuid.NewString()
	var result string
	if err := admin.QueryRow(ctx, publish, tenant, "IN", uuid.NewString(), "missing-change", requester, approver).Scan(&result); err != nil || result != "FORBIDDEN" {
		t.Fatalf("unapproved admin publication returned %q, %v", result, err)
	}
	if err := vendor.QueryRow(ctx, publish, tenant, "IN", uuid.NewString(), "missing-change", requester, approver).Scan(&result); err == nil {
		t.Fatal("vendor runtime can call the rate publisher")
	}
	store, _ := NewMemorySessionStore(time.Now)
	principal := func(subject, country string) Principal {
		return Principal{SessionID: uuid.NewString(), DisplayName: "Fixture admin", TenantID: tenant, SubjectID: subject,
			SelectedCountry: country, AllowedCountries: []string{"IN", "NG"}, Roles: []Role{RoleSuperAdmin},
			AuthMethods: []string{"webauthn"}, AuthenticatedAt: time.Now()}
	}
	a := issue(t, store, principal(requester, "IN"))
	b := issue(t, store, principal(approver, "IN"))
	crossCountry := issue(t, store, principal(uuid.NewString(), "NG"))
	foreign := principal(uuid.NewString(), "IN")
	foreign.TenantID = uuid.NewString()
	crossTenant := issue(t, store, foreign)
	h := &Handler{sessions: store, clock: time.Now, policy: policy, operations: ops,
		allowedOrigins: map[string]bool{"https://admin.planext4u.net": true}, requireMFA: true}
	mux := http.NewServeMux()
	const resource = "/admin/api/v1/operations"
	const rateResource = "/admin/api/v1/promotions/vendor-boost-rates"
	const exactRate = "?placement_code=FIXTURE_DISCOVERY&duration_seconds=3600"
	mux.HandleFunc("GET "+rateResource, h.vendorBoostRateWorkspace(reader))
	disabledMux := http.NewServeMux()
	disabledMux.HandleFunc("GET "+rateResource, h.vendorBoostRateWorkspace(nil))
	mux.HandleFunc("POST "+resource, h.submitOperation)
	mux.HandleFunc("POST "+resource+"/{change_id}/approve", h.approveOperation)
	post := func(path, token string, data any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(data)
		return serve(mux, "POST", path, body, token, resolveCSRF(t, store, token), "https://admin.planext4u.net")
	}
	expect := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("want HTTP %d, got %d: %s", status, w.Code, w.Body.String())
		}
	}
	readRate := func(handler http.Handler, token, query string) VendorBoostRateWorkspace {
		t.Helper()
		result := serve(handler, "GET", rateResource+query, nil, token, "", "")
		expect(result, http.StatusOK)
		var rate VendorBoostRateWorkspace
		if err := json.Unmarshal(result.Body.Bytes(), &rate); err != nil || result.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("invalid rate projection: %v", err)
		}
		return rate
	}
	expect(serve(mux, "GET", rateResource, nil, "", "", ""), http.StatusUnauthorized)
	if off := readRate(disabledMux, a, exactRate); off.Enabled || off.Head != nil || off.Country != "IN" ||
		off.PlacementCode != "FIXTURE_DISCOVERY" || off.DurationSeconds != 3600 {
		t.Fatal("disabled rate workspace exposed a head or lost its requested scope")
	}
	if availability := readRate(mux, a, ""); !availability.Enabled || availability.Head != nil || availability.Country != "IN" ||
		availability.PlacementCode != "" || availability.DurationSeconds != 0 {
		t.Fatal("availability did not return exact country and no implicit lookup")
	}
	if empty := readRate(mux, a, exactRate); !empty.Enabled || empty.Head != nil || empty.PlacementCode != "FIXTURE_DISCOVERY" || empty.DurationSeconds != 3600 {
		t.Fatal("unpublished exact scope was not empty")
	}
	for _, invalid := range []string{"?duration_seconds=3600", "?placement_code=FIXTURE_DISCOVERY",
		exactRate + "&country=NG", exactRate + "&placement_code=OTHER", exactRate + "&duration_seconds=3600",
		"?placement_code=%ZZ&duration_seconds=3600", "?placement_code=FIXTURE_DISCOVERY&duration_seconds=03600",
		"?placement_code=FIXTURE_DISCOVERY&duration_seconds=2147483648"} {
		expect(serve(mux, "GET", rateResource+invalid, nil, a, "", ""), http.StatusUnprocessableEntity)
	}
	now := time.Now().UTC().Truncate(time.Second)
	effective := now.Add(time.Hour)
	command := func(id, state string, expected int, at time.Time) map[string]any {
		terms := map[string]any{"placement_code": "FIXTURE_DISCOVERY", "duration_seconds": 3600, "expected_revision": expected,
			"state": state, "currency": "INR", "effective_at": at, "evidence_sha256": strings.Repeat("a", 64)}
		if state == "AVAILABLE" {
			terms["price_minor"], terms["expires_at"] = 850, at.Add(time.Hour)
		}
		return map[string]any{"domain": "CAMPAIGN", "action": adminops.ActionPublishVendorBoostRate, "target_id": id,
			"reason": "Approve synthetic BOOST placement rate", "payload": terms}
	}
	rateID := uuid.NewString()
	expect(post(resource, a, command(rateID, "AVAILABLE", 0, effective)), http.StatusForbidden)
	if err := ops.EnableVendorBoostRates(policy); err != nil {
		t.Fatal(err)
	}
	invalid := command(rateID, "PAUSED", 0, effective)
	invalid["payload"].(map[string]any)["price_minor"] = nil
	expect(post(resource, a, invalid), http.StatusUnprocessableEntity)
	fractional := command(rateID, "AVAILABLE", 0, effective)
	fractional["payload"].(map[string]any)["price_minor"] = json.Number("9007199254740990.5")
	expect(post(resource, a, fractional), http.StatusUnprocessableEntity)
	expect(post(resource, a, command(rateID, "AVAILABLE", 0, now.Add(-time.Hour))), http.StatusConflict)
	submit := func(token string, input map[string]any) adminops.Change {
		t.Helper()
		w := post(resource, token, input)
		expect(w, http.StatusCreated)
		var change adminops.Change
		if err := json.Unmarshal(w.Body.Bytes(), &change); err != nil || change.Status != adminops.StatusPending || change.Revision != 1 {
			t.Fatalf("expected an independent rate approval, got %v, %v", change, err)
		}
		return change
	}
	approve := func(token string, change adminops.Change) *httptest.ResponseRecorder {
		return post(resource+"/"+change.ID+"/approve", token, map[string]any{"expected_revision": change.Revision})
	}
	first := submit(a, command(rateID, "AVAILABLE", 0, effective))
	expect(approve(a, first), http.StatusConflict)
	expect(approve(crossCountry, first), http.StatusNotFound)
	exec := func(query string) {
		t.Helper()
		if _, err := root.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE FUNCTION admin.test_boost_rate_audit_failure() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'fixture audit failure'; END; $$`)
	exec(`CREATE TRIGGER test_boost_rate_audit_failure BEFORE INSERT ON admin.operation_events
		FOR EACH ROW WHEN (NEW.action='CAMPAIGN.PUBLISH_VENDOR_BOOST_RATE' AND NEW.reason='FOUR_EYES_APPROVED')
		EXECUTE FUNCTION admin.test_boost_rate_audit_failure()`)
	expect(approve(b, first), http.StatusServiceUnavailable)
	var count int
	if err := root.QueryRow(ctx, `SELECT count(*) FROM supply.boost_placement_rate_cards WHERE tenant_id=$1`, tenant).Scan(&count); err != nil || count != 0 {
		t.Fatalf("audit failure left %d rates, %v", count, err)
	}
	exec(`DROP TRIGGER test_boost_rate_audit_failure ON admin.operation_events`)
	expect(approve(b, first), http.StatusOK)
	expect(approve(b, first), http.StatusOK)
	head := readRate(mux, b, exactRate).Head
	if head == nil || head.ID != rateID || head.Revision != 1 || head.State != "AVAILABLE" || head.Currency != "INR" ||
		head.PriceMinor == nil || *head.PriceMinor != 850 || !head.EffectiveAt.Equal(effective) ||
		head.ExpiresAt == nil || !head.ExpiresAt.Equal(effective.Add(time.Hour)) || head.EvidenceSHA256 != strings.Repeat("a", 64) {
		t.Fatal("future approved revision was not projected with exact immutable terms")
	}
	if readRate(mux, crossCountry, exactRate).Head != nil || readRate(mux, crossTenant, exactRate).Head != nil ||
		readRate(mux, a, "?placement_code=OTHER&duration_seconds=3600").Head != nil ||
		readRate(mux, a, "?placement_code=FIXTURE_DISCOVERY&duration_seconds=3599").Head != nil ||
		readRate(disabledMux, a, exactRate).Head != nil {
		t.Fatal("head lookup crossed country, tenant, placement, duration, or disabled gate")
	}
	stale := submit(a, command(uuid.NewString(), "AVAILABLE", 0, effective.Add(time.Minute)))
	expect(approve(b, stale), http.StatusConflict)
	pauseID := uuid.NewString()
	pause := submit(a, command(pauseID, "PAUSED", 1, effective.Add(time.Minute)))
	expect(approve(b, pause), http.StatusOK)
	head = readRate(mux, b, exactRate).Head
	if head == nil || head.ID != pauseID || head.Revision != 2 || head.State != "PAUSED" ||
		head.PriceMinor != nil || head.ExpiresAt != nil || !head.EffectiveAt.Equal(effective.Add(time.Minute)) {
		t.Fatal("paused revision leaked previous price or failed to become the exact head")
	}
	if err := root.QueryRow(ctx, `SELECT count(*) FROM supply.boost_placement_rate_cards
		WHERE (id=$1 AND revision=1 AND state='AVAILABLE' AND price_minor=850 AND currency='INR' AND effective_at=$4)
		   OR (id=$2 AND revision=2 AND state='PAUSED' AND price_minor IS NULL AND expires_at IS NULL AND tenant_id=$3)`,
		rateID, pauseID, tenant, effective).Scan(&count); err != nil || count != 2 {
		t.Fatalf("expected exact approved rate history, got %d rows, %v", count, err)
	}
	if err := root.QueryRow(ctx, `SELECT count(*) FROM admin.operation_events WHERE tenant_id=$1
		AND action='CAMPAIGN.PUBLISH_VENDOR_BOOST_RATE' AND reason='FOUR_EYES_APPROVED'`, tenant).Scan(&count); err != nil || count != 2 {
		t.Fatalf("expected two durable approval receipts, got %d, %v", count, err)
	}

	// Competing proposals can both be submitted. The owner lock lets only one
	// independently approved change consume the same preceding revision.
	competing := []adminops.Change{
		submit(a, command(uuid.NewString(), "AVAILABLE", 2, effective.Add(2*time.Minute))),
		submit(a, command(uuid.NewString(), "AVAILABLE", 2, effective.Add(3*time.Minute))),
	}
	ready := make(chan struct{})
	responses := make(chan int, len(competing))
	csrf := resolveCSRF(t, store, b)
	for _, change := range competing {
		go func() {
			<-ready
			path := resource + "/" + change.ID + "/approve"
			body, _ := json.Marshal(map[string]int64{"expected_revision": change.Revision})
			responses <- serve(mux, "POST", path, body, b, csrf, "https://admin.planext4u.net").Code
		}()
	}
	close(ready)
	statuses := map[int]int{<-responses: 1}
	statuses[<-responses]++
	if statuses[http.StatusOK] != 1 || statuses[http.StatusConflict] != 1 {
		t.Fatalf("exactly one approval should advance revision 2: %v", statuses)
	}
	if err := root.QueryRow(ctx, `SELECT count(*) FROM supply.boost_placement_rate_cards WHERE tenant_id=$1 AND revision=3`, tenant).Scan(&count); err != nil || count != 1 {
		t.Fatalf("competing approval produced %d rate rows, %v", count, err)
	}
	if err := root.QueryRow(ctx, `SELECT count(*) FROM admin.changes WHERE id IN ($1,$2) AND status='EXECUTED'`, competing[0].ID, competing[1].ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("competing approval committed %d approval receipts, %v", count, err)
	}

	ngID := uuid.NewString()
	ng := command(ngID, "AVAILABLE", 0, effective)
	expect(post(resource, crossCountry, ng), http.StatusUnprocessableEntity)
	ng["payload"].(map[string]any)["currency"] = "NGN"
	ngApproval := submit(crossCountry, ng)
	ngApprover := issue(t, store, principal(uuid.NewString(), "NG"))
	expect(approve(ngApprover, ngApproval), http.StatusOK)
	ngHead := readRate(mux, ngApprover, exactRate)
	inHead := readRate(mux, b, exactRate)
	if ngHead.Country != "NG" || ngHead.Head == nil || ngHead.Head.ID != ngID || ngHead.Head.Currency != "NGN" || ngHead.Head.Revision != 1 ||
		inHead.Country != "IN" || inHead.Head == nil || inHead.Head.Currency != "INR" || inHead.Head.Revision != 3 {
		t.Fatal("country rate histories were mixed for the same placement and duration")
	}
}
