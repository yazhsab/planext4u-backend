//go:build integration

package supply_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

func TestPostgresVendorBoostDiscoveryFiltersAndPaginatesCurrentRates(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "VENDOR_BOOST_DISCOVERY_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	service, _ := supply.NewPostgresService(pool, time.Now)
	if err := service.EnablePromotionNewActivity(ctx); err != nil {
		t.Fatal(err)
	}
	handler, _ := supply.NewHandler(service)
	tenant, vendorID, otherVendor := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, subject := range []string{vendorID, otherVendor} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
			VALUES($1,$2,'fixture',$1,clock_timestamp())`, subject, tenant)
		for _, country := range []string{"IN", "NG"} {
			exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at)
				VALUES($1,$2,$3,$4,1,'APPROVED','Fixture vendor','SOLE_PROPRIETOR','Fixture owner',true,clock_timestamp(),clock_timestamp())`,
				uuid.NewString(), tenant, country, subject)
		}
	}
	seedPromotion := func(kind string, starts time.Time) string {
		t.Helper()
		id := uuid.NewString()
		exec(`INSERT INTO supply.promotions(id,tenant_id,country,vendor_identity_id,title,kind,budget_minor,currency,status,starts_at,ends_at,
			revision,submitted_at,reviewed_at,review_reason_code)
			VALUES($1,$2,'IN',$3,'Synthetic proposal',$4,2000,'INR','REVIEW_APPROVED',$5,$6,3,
			statement_timestamp(),statement_timestamp(),'PLANNING_APPROVED')`, id, tenant, vendorID, kind, starts, starts.Add(time.Hour))
		return id
	}
	id := seedPromotion("BOOST", time.Now().Add(time.Hour))
	get := func(id, subject, country, query string, expected int) supply.BoostPlacementPage {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/v1/vendor/promotions/"+id+"/boost-placements"+query, nil)
		r.Header.Set("X-Planext4u-Tenant", tenant)
		r.Header.Set("X-Planext4u-Country", country)
		r.Header.Set("X-Planext4u-Subject", subject)
		r.Header.Set("X-Planext4u-Roles", "VENDOR")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != expected || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("HTTP %d with no-store required, got %d: %s", expected, w.Code, w.Body.String())
		}
		var result supply.BoostPlacementPage
		if expected == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.PromotionID != id || result.PromotionRevision != 3 || result.Placements == nil {
				t.Fatalf("invalid placement page: %+v, %v", result, err)
			}
		}
		return result
	}
	const query = "?revision=3"
	get(id, otherVendor, "IN", query, http.StatusNotFound)
	get(id, vendorID, "NG", query, http.StatusNotFound)
	get(id, vendorID, "IN", "?revision=2", http.StatusConflict)
	get(seedPromotion("DISCOUNT", time.Now().Add(time.Hour)), vendorID, "IN", query, http.StatusConflict)
	for _, suffix := range []string{"&after=", "&after=bad", "&after=A&after=B", "&limit=20", "&revision=3"} {
		get(id, vendorID, "IN", query+suffix, http.StatusUnprocessableEntity)
	}
	if page := get(id, vendorID, "IN", query, http.StatusOK); len(page.Placements) != 0 || page.NextCursor != nil {
		t.Fatalf("empty rates were replaced with defaults: %+v", page)
	}

	insertRate := func(code, country, currency, state string, duration, revision int, price any, delay, expiry any) {
		t.Helper()
		exec(`INSERT INTO supply.boost_placement_rate_cards(id,tenant_id,country,placement_code,duration_seconds,revision,state,currency,
			price_minor,effective_at,expires_at,evidence_sha256)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,statement_timestamp()+$10::interval,statement_timestamp()+$11::interval,repeat('a',64))`,
			uuid.NewString(), tenant, country, code, duration, revision, state, currency, price, delay, expiry)
	}
	for i := 1; i <= 23; i++ {
		insertRate(fmt.Sprintf("PLACEMENT_%02d", i), "IN", "INR", "AVAILABLE", 3600, 1, 500, "0s", "1h")
	}
	insertRate("FOREIGN", "NG", "NGN", "AVAILABLE", 3600, 1, 500, "0s", "1h")
	insertRate("OTHER_DURATION", "IN", "INR", "AVAILABLE", 3601, 1, 500, "0s", "1h")
	insertRate("ABOVE_BUDGET", "IN", "INR", "AVAILABLE", 3600, 1, 2001, "0s", "1h")
	insertRate("NOT_YET_EFFECTIVE", "IN", "INR", "AVAILABLE", 3600, 1, 500, "1h", "2h")
	insertRate("WAS_ACTIVE", "IN", "INR", "AVAILABLE", 3600, 1, 500, "0s", "1h")
	insertRate("WAS_ACTIVE", "IN", "INR", "PAUSED", 3600, 2, nil, "0s", nil)
	first := get(id, vendorID, "IN", query, http.StatusOK)
	if len(first.Placements) != 20 || first.NextCursor == nil || *first.NextCursor != "PLACEMENT_20" {
		t.Fatalf("invalid first placement page: %+v", first)
	}
	for i, code := range first.Placements {
		if code != fmt.Sprintf("PLACEMENT_%02d", i+1) {
			t.Fatalf("out-of-order or ineligible placement: %s", code)
		}
	}
	next := get(id, vendorID, "IN", query+"&after="+*first.NextCursor, http.StatusOK)
	if strings.Join(next.Placements, ",") != "PLACEMENT_21,PLACEMENT_22,PLACEMENT_23" || next.NextCursor != nil {
		t.Fatalf("second page repeated or leaked a rate: %+v", next)
	}
	if got := get(seedPromotion("BOOST", time.Now().Add(-time.Minute)), vendorID, "IN", query, http.StatusOK); len(got.Placements) != 0 {
		t.Fatalf("started proposal discovered placements: %+v", got)
	}
}
