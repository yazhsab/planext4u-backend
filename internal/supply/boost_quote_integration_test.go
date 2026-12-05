//go:build integration

package supply_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

func TestPostgresVendorBoostQuoteUsesExplicitCurrentOwnerRate(t *testing.T) {
	const env = "VENDOR_BOOST_QUOTE_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || target.Hostname() != "127.0.0.1" || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("BOOST quote tests require a disposable local authority database")
		}
	}
	ctx, root := integrationfixture.Database(t, env)
	vendorPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	adminPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	ownerPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_supply_owner")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	assertCode := func(err error, code string) {
		t.Helper()
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != code {
			t.Fatalf("SQLSTATE %s required: %v", code, err)
		}
	}
	var now time.Time
	if err := root.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	vendor, _ := supply.NewPostgresService(vendorPool, clock)
	admin, _ := supply.NewPostgresService(adminPool, clock)
	if err := vendor.EnablePromotionNewActivity(ctx); err != nil {
		t.Fatal(err)
	}
	live, _ := adminpolicy.NewService(adminPool, clock)
	fallback, _ := adminops.NewPostgresDomainExecutor(adminPool, clock)
	review, _ := adminops.NewVendorPromotionReviewExecutor(admin, live, fallback, clock)
	router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainCampaign: review})
	ops, _ := adminops.NewPostgresService(adminPool, clock, router)
	ops.SetAuthorizer(live)
	handler, err := supply.NewHandler(vendor)
	if err != nil {
		t.Fatal(err)
	}

	actor := supply.Actor{TenantID: uuid.NewString(), Country: "IN", Subject: uuid.NewString(), Roles: []string{"VENDOR"}}
	other := actor
	other.Subject = uuid.NewString()
	foreign := actor
	foreign.TenantID, foreign.Subject = uuid.NewString(), uuid.NewString()
	for _, a := range []supply.Actor{actor, other, foreign} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
			VALUES($1,$2,'fixture',$1,clock_timestamp())`, a.Subject, a.TenantID)
		for _, country := range []string{"IN", "NG"} {
			exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,
				business_type,contact_name,verified,created_at,updated_at)
				VALUES($1,$2,$3,$4,1,'APPROVED','Fixture vendor','SOLE_PROPRIETOR','Fixture owner',true,clock_timestamp(),clock_timestamp())`,
				uuid.NewString(), a.TenantID, country, a.Subject)
		}
	}

	principal := func() adminops.Principal {
		return adminops.Principal{TenantID: actor.TenantID, Country: actor.Country, SubjectID: uuid.NewString(),
			Roles: []string{adminpolicy.SuperAdmin}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
	}
	requester, approver := principal(), principal()
	approve := func(p supply.Promotion) {
		t.Helper()
		pending, replay, err := vendor.SubmitPromotion(ctx, actor, p.ID, "boost-submit-"+p.ID, p.Revision)
		if err != nil || replay || pending.Status != supply.PromotionPendingReview {
			t.Fatalf("submit exact planning draft: %v", err)
		}
		proposal, err := ops.Submit(requester, adminops.Command{Domain: adminops.DomainCampaign, Action: adminops.ActionVendorPromotionApprove,
			TargetID: p.ID, Reason: "Reviewed synthetic planning proposal", CorrelationID: "boost-review-" + p.ID,
			Payload: map[string]any{"expected_revision": pending.Revision}})
		if err != nil || proposal.Status != adminops.StatusPending {
			t.Fatalf("create governed planning review: %v", err)
		}
		if _, err := ops.Approve(requester, proposal.ID, proposal.Revision); !errors.Is(err, adminops.ErrFourEyesRequired) {
			t.Fatalf("same actor approved planning review: %v", err)
		}
		approved, err := ops.Approve(approver, proposal.ID, proposal.Revision)
		if err != nil || approved.Status != adminops.StatusExecuted {
			t.Fatalf("independent planning approval: %v", err)
		}
	}

	const placement = "CLASSIFIEDS_FIXTURE"
	const duration = 3600
	start := now.UTC().Truncate(time.Second).Add(time.Hour)
	draft, replay, err := vendor.UpsertPromotion(actor, "boost-quote-fixture-one", supply.Promotion{
		Title: "Synthetic BOOST planning proposal", Kind: "BOOST", Budget: supply.Money{AmountMinor: 2000, Currency: "INR"},
		StartsAt: start, EndsAt: start.Add(time.Hour),
	})
	if err != nil || replay || draft.Status != supply.PromotionDraft {
		t.Fatalf("create vendor planning draft: %v", err)
	}

	get := func(a supply.Actor, id, query string, want int) supply.BoostPlacementQuote {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/vendor/promotions/"+id+"/boost-quote"+query, nil)
		req.Header.Set("X-Planext4u-Tenant", a.TenantID)
		req.Header.Set("X-Planext4u-Country", a.Country)
		req.Header.Set("X-Planext4u-Subject", a.Subject)
		req.Header.Set("X-Planext4u-Roles", strings.Join(a.Roles, ","))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != want || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("HTTP %d required with no-store, got %d: %s", want, response.Code, response.Body.String())
		}
		var quote supply.BoostPlacementQuote
		if want == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &quote); err != nil ||
				quote.PromotionID != id || quote.Available != (quote.Terms != nil) {
				t.Fatalf("invalid quote DTO: %v", err)
			}
		}
		return quote
	}
	query := func(revision int64, code string) string {
		return "?revision=" + strconv.FormatInt(revision, 10) + "&placement_code=" + code
	}
	get(actor, draft.ID, query(draft.Revision, placement), http.StatusConflict)
	approve(draft)
	get(actor, draft.ID, query(2, placement), http.StatusConflict)
	otherCountry := actor
	otherCountry.Country = "NG"
	for _, a := range []supply.Actor{other, foreign, otherCountry} {
		get(a, draft.ID, query(3, placement), http.StatusNotFound)
	}
	customer := actor
	customer.Roles = []string{"CUSTOMER"}
	get(customer, draft.ID, query(3, placement), http.StatusForbidden)
	for _, malformed := range []string{"", "?revision=03&placement_code=" + placement,
		"?revision=3&revision=3&placement_code=" + placement,
		"?revision=9007199254740992&placement_code=" + placement,
		"?revision=3&placement_code=" + strings.ToLower(placement),
		"?revision=3&placement_code=%ZZ", query(3, placement) + "&amount=1"} {
		get(actor, draft.ID, malformed, http.StatusUnprocessableEntity)
	}
	if quote := get(actor, draft.ID, query(3, placement), http.StatusOK); quote.Available {
		t.Fatal("empty policy supplied a price")
	}

	const insert = `INSERT INTO supply.boost_placement_rate_cards
		(id,tenant_id,country,placement_code,duration_seconds,revision,state,currency,price_minor,effective_at,expires_at,evidence_sha256)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,statement_timestamp()+$10::integer*interval '1 millisecond',
		CASE WHEN $11::integer IS NULL THEN NULL ELSE statement_timestamp()+$11::integer*interval '1 millisecond' END,repeat('a',64))
		RETURNING effective_at`
	rate := func(country, currency, code string, seconds, revision int, state string, price any, effective int, expiry any) (string, time.Time) {
		t.Helper()
		id := uuid.NewString()
		var starts time.Time
		if err := ownerPool.QueryRow(ctx, insert, id, actor.TenantID, country, code, seconds, revision, state, currency,
			price, effective, expiry).Scan(&starts); err != nil {
			t.Fatal(err)
		}
		return id, starts.UTC()
	}
	const oneHour = 3_600_000
	const oneMinute = 60_000
	rateID, _ := rate("IN", "INR", placement, duration, 1, "AVAILABLE", 1500, 0, oneHour)
	rate("NG", "NGN", "FOREIGN_RATE", duration, 1, "AVAILABLE", 1000, 0, oneHour)
	rate("IN", "INR", "ABOVE_BUDGET", duration, 1, "AVAILABLE", 2001, 0, oneHour)
	rate("IN", "INR", "OTHER_DURATION", duration+1, 1, "AVAILABLE", 1000, 0, oneHour)
	for _, unavailable := range []string{"FOREIGN_RATE", "ABOVE_BUDGET", "OTHER_DURATION", "UNCONFIGURED"} {
		if q := get(actor, draft.ID, query(3, unavailable), http.StatusOK); q.Available {
			t.Fatalf("unexpected terms for %s", unavailable)
		}
	}
	readPromotion := func() string {
		t.Helper()
		var fingerprint string
		if err := root.QueryRow(ctx, `SELECT encode(sha256(convert_to(to_jsonb(p)::text,'UTF8')),'hex')
			FROM supply.promotions p WHERE p.id=$1`, draft.ID).Scan(&fingerprint); err != nil {
			t.Fatal(err)
		}
		return fingerprint
	}
	original := readPromotion()
	first := get(actor, draft.ID, query(3, placement), http.StatusOK)
	if first.Terms == nil || first.Terms.RateID != rateID || first.Terms.RateRevision != 1 ||
		first.Terms.Price != (supply.Money{AmountMinor: 1500, Currency: "INR"}) ||
		!first.Terms.StartsAt.Equal(start) || !first.Terms.EndsAt.Equal(start.Add(time.Hour)) ||
		first.Terms.ValidUntil.After(start) {
		t.Fatalf("quote did not preserve exact terms: %+v", first)
	}
	var denied time.Time
	args := []any{uuid.NewString(), actor.TenantID, "IN", placement, duration, 2, "AVAILABLE", "INR", 1000, 0, oneHour}
	assertCode(vendorPool.QueryRow(ctx, insert, args...).Scan(&denied), "42501")
	assertCode(adminPool.QueryRow(ctx, insert, args...).Scan(&denied), "42501")
	var count int
	assertCode(vendorPool.QueryRow(ctx, "SELECT count(*) FROM supply.boost_placement_rate_cards").Scan(&count), "42501")
	_, err = ownerPool.Exec(ctx, "UPDATE supply.boost_placement_rate_cards SET price_minor=1 WHERE id=$1", rateID)
	assertCode(err, "23514")
	_, err = ownerPool.Exec(ctx, "TRUNCATE supply.boost_placement_rate_cards")
	assertCode(err, "23514")
	args[5] = 3
	assertCode(ownerPool.QueryRow(ctx, insert, args...).Scan(&denied), "23514")

	// A committed future pause bounds the current quote and never restores a
	// former price. A newer explicit revision may reopen the package.
	const expires = "EXPIRING_RATE"
	rate("IN", "INR", expires, duration, 1, "AVAILABLE", 1000, 0, oneHour)
	rate("IN", "INR", expires, duration, 2, "AVAILABLE", 1200, 100, 300)
	_, pauseAt := rate("IN", "INR", placement, duration, 2, "PAUSED", nil, 600, nil)
	quoted := get(actor, draft.ID, query(3, placement), http.StatusOK)
	if quoted.Terms == nil || !quoted.Terms.ValidUntil.Equal(pauseAt) {
		t.Fatalf("scheduled supersession did not bound quote validity: %+v", quoted)
	}
	exec(`SELECT pg_sleep(GREATEST(0,EXTRACT(EPOCH FROM ($1::timestamptz-clock_timestamp()))))`, pauseAt)
	if q := get(actor, draft.ID, query(3, placement), http.StatusOK); q.Available {
		t.Fatal("paused policy revived earlier price")
	}
	if q := get(actor, draft.ID, query(3, expires), http.StatusOK); q.Available {
		t.Fatal("expired policy revived earlier price")
	}
	reopened, _ := rate("IN", "INR", placement, duration, 3, "AVAILABLE", 1800, 0, oneMinute)
	reopenedQuote := get(actor, draft.ID, query(3, placement), http.StatusOK)
	if reopenedQuote.Terms == nil || reopenedQuote.Terms.RateID != reopened || reopenedQuote.Terms.RateRevision != 3 {
		t.Fatal("current owner rate was not selected")
	}

	exec(`UPDATE supply.vendor_applications SET verified=false,status='REJECTED'
		WHERE tenant_id=$1 AND country='IN' AND vendor_identity_id=$2`, actor.TenantID, actor.Subject)
	get(actor, draft.ID, query(3, placement), http.StatusForbidden)
	exec(`UPDATE supply.vendor_applications SET verified=true,status='APPROVED'
		WHERE tenant_id=$1 AND country='IN' AND vendor_identity_id=$2`, actor.TenantID, actor.Subject)
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
		VALUES($1,$2,'SCHEDULED',clock_timestamp()-interval '1 minute',clock_timestamp())`, uuid.NewString(), actor.Subject)
	get(actor, draft.ID, query(3, placement), http.StatusForbidden)
	if readPromotion() != original {
		t.Fatal("informational quote altered the planning-approved promotion")
	}
}
