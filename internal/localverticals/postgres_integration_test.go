//go:build integration

package localverticals

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	localTenantOne = "12000000-0000-4000-8000-000000000001"
	localTenantTwo = "12000000-0000-4000-8000-000000000002"
	localOwner     = "22000000-0000-4000-8000-000000000001"
	localBuyer     = "22000000-0000-4000-8000-000000000002"
	localVerifier  = "32000000-0000-4000-8000-000000000001"
	localMedia     = "42000000-0000-4000-8000-000000000001"
)

func TestPostgresLocalVerticalsHomesClassifiedEncryptionRestartAndIsolation(t *testing.T) {
	databaseURL := os.Getenv("LOCAL_VERTICALS_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("LOCAL_VERTICALS_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS local_verticals CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanup, `DROP SCHEMA IF EXISTS local_verticals CASCADE`)
	})
	for _, path := range []string{"../../migrations/platform/000006_phase5_roles.up.sql", "../../migrations/local_verticals/000001_local_verticals.up.sql", "../../migrations/local_verticals/000002_durable_marketplace_runtime.up.sql", "../../migrations/local_verticals/000004_owner_workflows.up.sql", "../../migrations/local_verticals/000005_hosted_owner_authority.up.sql", "../../migrations/local_verticals/000006_paid_listing_plans.up.sql", "../../migrations/local_verticals/000007_owner_withdrawal.up.sql", "../../migrations/local_verticals/000008_public_home_geo.up.sql"} {
		migration, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if _, applyErr := pool.Exec(ctx, string(migration)); applyErr != nil {
			t.Fatalf("apply %s: %v", path, applyErr)
		}
	}
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	_, err = pool.Exec(ctx, `INSERT INTO local_verticals.policies (tenant_id,country,version,currency,estimator_version,review_terms,classified_lifetime_seconds,feature_lifetime_seconds,report_review_threshold,updated_at) VALUES ($1,'IN','market-v1','INR','homes-avm-v1',ARRAY['manual-review'],2592000,604800,1,$2)`, localTenantOne, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO local_verticals.owner_verifications (tenant_id,country,owner_identity_id,status,evidence_reference,verified_by_identity_id,verified_at,valid_until) VALUES ($1,'IN',$2,'VERIFIED','kyc-evidence-001',$3,$4,$4::timestamptz+interval '365 days')`, localTenantOne, localOwner, localVerifier, now)
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("local-contact-encryption-key-001")
	service, err := NewPostgresService(pool, func() time.Time { return now }, key)
	if service != nil {
		service.SetMediaValidator(domainTestMediaAuthority{})
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	owner := Actor{TenantID: localTenantOne, Country: "IN", Subject: localOwner, Roles: []string{"CUSTOMER"}}
	buyer := Actor{TenantID: localTenantOne, Country: "IN", Subject: localBuyer, Roles: []string{"CUSTOMER"}}
	homeRequest := HomeListingRequest{Title: "Verified Chennai Villa", PropertyType: "VILLA", Purpose: "SALE", Locality: "Chennai", Latitude: 13.0827, Longitude: 80.2707, AreaSqFt: 2000, Bedrooms: 3, Price: Money{AmountMinor: 100000000, Currency: "INR"}, Amenities: []string{"Parking", "Garden"}, MediaAssetIDs: []string{localMedia}}
	home, replay, err := service.CreateHome(owner, "home-create-postgres-000001", homeRequest)
	if err != nil || replay || !home.KYCVerified || home.Status != "DRAFT" || home.Estimate.Amount != nil || home.Estimate.Availability != "UNAVAILABLE" {
		t.Fatalf("home=%#v replay=%t err=%v", home, replay, err)
	}
	restarted, err := NewPostgresService(pool, func() time.Time { return now }, key)
	if restarted != nil {
		restarted.SetMediaValidator(domainTestMediaAuthority{})
	}
	if err != nil {
		t.Fatal(err)
	}
	homeReplay, replay, err := restarted.CreateHome(owner, "home-create-postgres-000001", homeRequest)
	if err != nil || !replay || homeReplay.ID != home.ID {
		t.Fatalf("home replay=%#v replay=%t err=%v", homeReplay, replay, err)
	}
	home, replay, err = restarted.PublishHome(owner, "home-publish-postgres-0001", home.ID, home.Revision)
	if err != nil || replay || home.Status != "ACTIVE" {
		t.Fatalf("publish=%#v replay=%t err=%v", home, replay, err)
	}
	homes, err := restarted.SearchHomes(buyer, HomeSearch{Query: "villa", Locality: "Chennai"})
	if err != nil || len(homes.Items) != 1 {
		t.Fatalf("homes=%#v err=%v", homes, err)
	}

	t.Run("nearby discovery uses only public coarse cells", func(t *testing.T) {
		defer func() {
			_, _ = pool.Exec(ctx, `UPDATE local_verticals.home_listings SET latitude=$2,longitude=$3 WHERE id=$1`, home.ID, homeRequest.Latitude, homeRequest.Longitude)
		}()
		point := approximateHomeLocation(homeRequest.Latitude, homeRequest.Longitude)
		for _, foreign := range []Actor{{TenantID: localTenantTwo, Country: "IN", Subject: localBuyer, Roles: []string{"CUSTOMER"}}, {TenantID: localTenantOne, Country: "NG", Subject: localBuyer, Roles: []string{"CUSTOMER"}}} {
			hidden, err := restarted.SearchHomes(foreign, HomeSearch{CenterLatitude: geoPtr(point.CenterLatitude), CenterLongitude: geoPtr(point.CenterLongitude), RadiusKM: geoPtr(10)})
			if err != nil || len(hidden.Items) != 0 {
				t.Fatalf("geo escaped tenant/country: %+v %v", hidden, err)
			}
		}

		for _, position := range [][2]float64{{point.CenterLatitude - .001, point.CenterLongitude - .001}, {point.CenterLatitude + .001, point.CenterLongitude + .001}} {
			if _, err := pool.Exec(ctx, `UPDATE local_verticals.home_listings SET latitude=$2,longitude=$3 WHERE id=$1`, home.ID, position[0], position[1]); err != nil {
				t.Fatal(err)
			}
			var sqlLat, sqlLon float64
			if err := pool.QueryRow(ctx, `SELECT local_verticals.home_public_latitude($1),local_verticals.home_public_longitude($1,$2)`, position[0], position[1]).Scan(&sqlLat, &sqlLon); err != nil {
				t.Fatal(err)
			}
			if math.Abs(sqlLat-point.CenterLatitude) > 1e-8 || math.Abs(sqlLon-point.CenterLongitude) > 1e-8 {
				t.Fatalf("Go/SQL public grid mismatch: %.10f/%.10f vs %+v", sqlLat, sqlLon, point)
			}
			near, err := restarted.SearchHomes(buyer, HomeSearch{CenterLatitude: geoPtr(point.CenterLatitude), CenterLongitude: geoPtr(point.CenterLongitude), RadiusKM: geoPtr(10)})
			if err != nil || len(near.Items) != 1 || near.SearchArea == nil {
				t.Fatalf("nearby home: %+v %v", near, err)
			}
			encoded, _ := json.Marshal(publicHomes(near))
			var wire map[string]any
			_ = json.Unmarshal(encoded, &wire)
			row := wire["items"].([]any)[0].(map[string]any)
			if row["latitude"] != nil || row["longitude"] != nil || row["approximate_location"] == nil {
				t.Fatalf("private coordinates in geo results: %s", encoded)
			}
			far, err := restarted.SearchHomes(buyer, HomeSearch{CenterLatitude: geoPtr(point.CenterLatitude + 2), CenterLongitude: geoPtr(point.CenterLongitude), RadiusKM: geoPtr(10)})
			if err != nil || len(far.Items) != 0 {
				t.Fatalf("far coarse cell included: %+v %v", far, err)
			}
		}
		for _, position := range [][2]float64{{-90, -180}, {90, 180}, {89.95, 179.999}, {-89.95, -179.99}, {0, 180}} {
			expected := approximateHomeLocation(position[0], position[1])
			var lat, lon float64
			if err := pool.QueryRow(ctx, `SELECT local_verticals.home_public_latitude($1),local_verticals.home_public_longitude($1,$2)`, position[0], position[1]).Scan(&lat, &lon); err != nil || math.Abs(lat-expected.CenterLatitude) > 1e-8 || math.Abs(lon-expected.CenterLongitude) > 1e-8 {
				t.Fatalf("polar/dateline SQL grid mismatch: %+v %.10f/%.10f %v", expected, lat, lon, err)
			}
		}
	})
	inquiry, replay, err := restarted.Inquire(buyer, "home-inquiry-postgres-0001", home.ID, "Please share ownership details")
	if err != nil || replay || inquiry.Status != "OPEN" {
		t.Fatalf("inquiry=%#v replay=%t err=%v", inquiry, replay, err)
	}
	visit, replay, err := restarted.ScheduleVisit(buyer, "home-visit-postgres-000001", home.ID, now.Add(2*time.Hour))
	if err != nil || replay || visit.Status != "REQUESTED" {
		t.Fatalf("visit=%#v replay=%t err=%v", visit, replay, err)
	}

	provider := newSyntheticPlanProvider(func() time.Time { return now })
	restarted.SetPlanProvider(provider)
	if _, _, err := restarted.UpgradeHome(owner, "home-premium-unpaid-key", home.ID, "PREMIUM"); !errors.Is(err, ErrPlanUnverified) {
		t.Fatalf("free premium accepted: %v", err)
	}
	planSession, err := restarted.StartPlanSession(owner, "home-premium-purchase01", PlanRequest{ListingKind: "HOME", ListingID: home.ID, Plan: "PREMIUM"})
	if err != nil || planSession.Status != "PENDING" || planSession.Price == nil {
		t.Fatalf("hosted plan purchase: %+v %v", planSession, err)
	}
	if _, err := restarted.StartPlanSession(owner, "home-premium-purchase01", PlanRequest{ListingKind: "HOME", ListingID: home.ID, Plan: "FEATURED"}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("plan key payload changed: %v", err)
	}
	if _, _, err := restarted.UpgradeHome(owner, "home-premium-pending-key", home.ID, "PREMIUM"); !errors.Is(err, ErrPlanUnverified) {
		t.Fatalf("pending plan became paid: %v", err)
	}
	if _, err := restarted.RefreshPlanSession(buyer, planSession.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign purchase read: %v", err)
	}
	provider.change("plan-"+planSession.ID, func(value *PlanProviderResult) {
		until := now.Add(24 * time.Hour)
		value.Status = "VERIFIED"
		value.PaymentStatus = "AUTHORIZATION_PENDING"
		value.VerifiedUntil = &until
	})
	if _, err := restarted.RefreshPlanSession(owner, planSession.ID); !errors.Is(err, ErrPlanUnverified) {
		t.Fatalf("uncaptured plan accepted: %v", err)
	}
	provider.change("plan-"+planSession.ID, func(value *PlanProviderResult) { value.PaymentStatus = "CAPTURED" })
	verifiedPlan, err := restarted.RefreshPlanSession(owner, planSession.ID)
	if err != nil || verifiedPlan.Status != "VERIFIED" {
		t.Fatalf("captured plan not verified: %+v %v", verifiedPlan, err)
	}
	home, replay, err = restarted.UpgradeHome(owner, "home-upgrade-postgres-0001", home.ID, "PREMIUM")
	if err != nil || replay || home.Plan != "PREMIUM" || home.FeaturedUntil == nil {
		t.Fatalf("upgrade=%#v replay=%t err=%v", home, replay, err)
	}

	classifiedRequest := ClassifiedRequest{Category: "FURNITURE", Title: "Solid wood dining table", Description: "Well maintained table for six people", Price: Money{AmountMinor: 500000, Currency: "INR"}, Locality: "Chennai", MediaAssetIDs: []string{localMedia}, Contact: "+919999999999", WhatsAppEnabled: true}
	classified, replay, err := restarted.CreateClassified(owner, "classified-create-postgres-01", classifiedRequest)
	if err != nil || replay || classified.Status != "PUBLISHED" || classified.ContactRevealed != "" {
		t.Fatalf("classified=%#v replay=%t err=%v", classified, replay, err)
	}
	var ciphertext []byte
	if err := pool.QueryRow(ctx, `SELECT encrypted_contact FROM local_verticals.classified_listings WHERE id=$1`, classified.ID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, []byte(classifiedRequest.Contact)) {
		t.Fatal("classified contact stored as plaintext")
	}
	revealed, err := restarted.RevealContact(buyer, classified.ID, ContactRequest{Channel: "WHATSAPP", Consent: true})
	if err != nil || revealed.ContactRevealed != classifiedRequest.Contact {
		t.Fatalf("revealed=%#v err=%v", revealed, err)
	}
	reported, replay, err := restarted.ReportClassified(buyer, "classified-report-postgres-01", classified.ID, ReportRequest{Reason: "SCAM", Details: "The listing ownership could not be verified"})
	if err != nil || replay || reported.ReportCount != 1 || reported.Status != "PENDING_REVIEW" {
		t.Fatalf("reported=%#v replay=%t err=%v", reported, replay, err)
	}

	promoted, err := restarted.Home(owner, home.ID)
	if err != nil || promoted.Plan != "PREMIUM" || promoted.planSessionID != planSession.ID {
		t.Fatalf("paid plan receipt not bound: %+v %v", promoted, err)
	}
	provider.change("plan-"+planSession.ID, func(value *PlanProviderResult) { value.Status = "REVOKED" })
	if _, err := restarted.RefreshPlanSession(owner, planSession.ID); err != nil {
		t.Fatal(err)
	}
	demoted, err := restarted.Home(owner, home.ID)
	if err != nil || demoted.Plan != "STANDARD" || demoted.FeaturedUntil != nil {
		t.Fatalf("revoked entitlement remained featured: %+v %v", demoted, err)
	}

	t.Run("market valuation uses independent verified evidence and bounded cache", func(t *testing.T) {
		originalNow := now
		defer func() {
			now = originalNow
			restarted.SetValuationProvider(nil)
			_, _ = pool.Exec(ctx, `UPDATE local_verticals.home_listings SET area_sq_ft=$2 WHERE id=$1`, home.ID, homeRequest.AreaSqFt)
		}()
		unavailable, err := restarted.EstimateHome(buyer, home.ID)
		if err != nil || unavailable.Availability != "UNAVAILABLE" || unavailable.Amount != nil {
			t.Fatalf("unconfigured estimate fabricated price: %+v %v", unavailable, err)
		}
		provider := &syntheticValuationProvider{now: func() time.Time { return now }, fail: true}
		restarted.SetValuationProvider(provider)
		unavailable, err = restarted.EstimateHome(buyer, home.ID)
		if err != nil || unavailable.Availability != "UNAVAILABLE" || unavailable.Amount != nil {
			t.Fatalf("outage fabricated price: %+v %v", unavailable, err)
		}
		provider.fail = false
		provider.modify = func(value *ValuationResult) { value.SampleCount = 1 }
		unavailable, err = restarted.EstimateHome(buyer, home.ID)
		if err != nil || unavailable.Availability != "UNAVAILABLE" || unavailable.Amount != nil {
			t.Fatalf("weak evidence fabricated price: %+v %v", unavailable, err)
		}
		provider.modify = nil
		verified, err := restarted.EstimateHome(buyer, home.ID)
		if err != nil || verified.Availability != "AVAILABLE" || verified.Amount == nil || verified.Amount.AmountMinor != 12000000 {
			t.Fatalf("verified valuation: %+v %v", verified, err)
		}
		before := provider.calls
		cached, err := restarted.EstimateHome(buyer, home.ID)
		if err != nil || cached.Availability != "AVAILABLE" || provider.calls != before {
			t.Fatalf("cache repeated provider lookup: %+v %v calls=%d", cached, err, provider.calls)
		}
		last := provider.requests[len(provider.requests)-1]
		if last.AreaSqFt != homeRequest.AreaSqFt || last.Latitude != homeRequest.Latitude || last.Country != "IN" || last.Currency != "INR" {
			t.Fatalf("provider received fake property facts: %+v", last)
		}
		public, err := restarted.Home(buyer, home.ID)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(publicHome(public))
		if bytes.Contains(encoded, []byte("facts_digest")) {
			t.Fatal("private property fingerprint exposed")
		}
		if _, err := pool.Exec(ctx, `UPDATE local_verticals.home_listings SET area_sq_ft=3000,revision=revision+1 WHERE id=$1`, home.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := restarted.EstimateHome(buyer, home.ID); err != nil || provider.calls != before+1 || provider.requests[len(provider.requests)-1].AreaSqFt != 3000 {
			t.Fatalf("changed facts reused stale valuation: %v", err)
		}
		now = now.Add(25 * time.Hour)
		provider.fail = true
		expired, err := restarted.EstimateHome(buyer, home.ID)
		if err != nil || expired.Availability != "UNAVAILABLE" || expired.Amount != nil {
			t.Fatalf("stale market price remained available: %+v %v", expired, err)
		}
	})
	wrongTenant := Actor{TenantID: localTenantTwo, Country: "IN", Subject: localBuyer, Roles: []string{"CUSTOMER"}}
	if _, err := restarted.Home(wrongTenant, home.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant home err=%v", err)
	}

	owned, err := restarted.OwnedHomes(owner, ActivityFilter{Limit: 1})
	if err != nil || len(owned.Items) != 1 || owned.Items[0].ID != home.ID {
		t.Fatalf("owner recovery: %+v %v", owned, err)
	}
	emptyOwned, err := restarted.OwnedHomes(buyer, ActivityFilter{})
	if err != nil || len(emptyOwned.Items) != 0 {
		t.Fatalf("foreign owner recovery: %+v %v", emptyOwned, err)
	}
	inbox, err := restarted.Inquiries(owner, ActivityFilter{})
	if err != nil || len(inbox.Items) != 1 || inbox.Items[0].ID != inquiry.ID || !hasAction(inbox.Items[0].AllowedActions, "ANSWERED") {
		t.Fatalf("owner inbox: %+v %v", inbox, err)
	}
	outsider := buyer
	outsider.Subject = localVerifier
	hidden, err := restarted.Inquiries(outsider, ActivityFilter{})
	if err != nil || len(hidden.Items) != 0 {
		t.Fatalf("inbox privacy: %+v %v", hidden, err)
	}
	if _, _, err := restarted.TransitionInquiry(buyer, "inquiry-buyer-answer-key", inquiry.ID, 1, ActivityTransition{Status: "ANSWERED", Response: "Buyer cannot impersonate owner"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("buyer answered: %v", err)
	}
	answered, replay, err := restarted.TransitionInquiry(owner, "inquiry-owner-answer-key", inquiry.ID, 1, ActivityTransition{Status: "ANSWERED", Response: "Please review the ownership documents at the visit"})
	if err != nil || replay || answered.Revision != 2 || answered.Status != "ANSWERED" {
		t.Fatalf("answer: %+v %v %v", answered, replay, err)
	}
	if _, replay, err := restarted.TransitionInquiry(owner, "inquiry-owner-answer-key", inquiry.ID, 1, ActivityTransition{Status: "ANSWERED", Response: "Please review the ownership documents at the visit"}); err != nil || !replay {
		t.Fatalf("answer replay: %v %v", replay, err)
	}
	if _, _, err := restarted.TransitionInquiry(owner, "inquiry-owner-answer-key", inquiry.ID, 2, ActivityTransition{Status: "ANSWERED", Response: "Please review the ownership documents at the visit"}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("answer changed revision replay: %v", err)
	}
	if _, _, err := restarted.TransitionVisit(buyer, "visit-buyer-confirm-key", visit.ID, 1, ActivityTransition{Status: "CONFIRMED"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("visitor self-confirmed: %v", err)
	}
	confirmed, _, err := restarted.TransitionVisit(owner, "visit-owner-confirm-key", visit.ID, 1, ActivityTransition{Status: "CONFIRMED"})
	if err != nil || confirmed.Status != "CONFIRMED" || confirmed.Revision != 2 {
		t.Fatalf("confirmation: %+v %v", confirmed, err)
	}
	if _, _, err := restarted.TransitionVisit(owner, "visit-early-complete-key", visit.ID, 2, ActivityTransition{Status: "COMPLETED"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("future visit completed: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE local_verticals.owner_verifications SET status='REVOKED' WHERE owner_identity_id=$1`, localOwner); err != nil {
		t.Fatal(err)
	}
	if _, _, err := restarted.TransitionVisit(buyer, "visit-buyer-cancel-key", visit.ID, 2, ActivityTransition{Status: "CANCELLED"}); err != nil {
		t.Fatalf("cannot cancel after revoked verification: %v", err)
	}
	if _, _, err := restarted.Inquire(buyer, "inquiry-revoked-owner-key", home.ID, "Must not reach revoked owner"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked new inquiry: %v", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE local_verticals.owner_verifications SET status='VERIFIED' WHERE owner_identity_id=$1`, localOwner); err != nil {
		t.Fatal(err)
	}
	var homeRows, classifiedRows, inquiryRows, visitRows, reportRows, replayRows int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM local_verticals.home_listings),(SELECT count(*) FROM local_verticals.classified_listings),(SELECT count(*) FROM local_verticals.home_inquiries),(SELECT count(*) FROM local_verticals.home_visits),(SELECT count(*) FROM local_verticals.reports),(SELECT count(*) FROM local_verticals.idempotency_records)`).Scan(&homeRows, &classifiedRows, &inquiryRows, &visitRows, &reportRows, &replayRows); err != nil {
		t.Fatal(err)
	}
	if homeRows != 1 || classifiedRows != 1 || inquiryRows != 1 || visitRows != 1 || reportRows != 1 || replayRows < 7 {
		t.Fatalf("rows homes=%d classifieds=%d inquiries=%d visits=%d reports=%d replays=%d", homeRows, classifiedRows, inquiryRows, visitRows, reportRows, replayRows)
	}

	t.Run("publish reads current verification authority", func(t *testing.T) {
		draft, _, err := restarted.CreateHome(owner, "home-revoked-authority-create1", homeRequest)
		if err != nil || !draft.KYCVerified {
			t.Fatalf("verified draft: %+v %v", draft, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE local_verticals.owner_verifications SET status='REVOKED' WHERE tenant_id=$1 AND owner_identity_id=$2`, owner.TenantID, owner.Subject); err != nil {
			t.Fatal(err)
		}
		if _, _, err := restarted.PublishHome(owner, "home-revoked-authority-publish", draft.ID, draft.Revision); !errors.Is(err, ErrForbidden) {
			t.Fatalf("revoked verification published stale draft: %v", err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM local_verticals.owner_verifications WHERE tenant_id=$1 AND owner_identity_id=$2`, owner.TenantID, owner.Subject); err != nil {
			t.Fatal(err)
		}
		if _, _, err := restarted.PublishHome(owner, "home-revoked-authority-publish", draft.ID, draft.Revision); !errors.Is(err, ErrForbidden) {
			t.Fatalf("missing verification published stale draft: %v", err)
		}
		unverified, _, err := restarted.CreateHome(owner, "home-new-authority-create-001", homeRequest)
		if err != nil || unverified.KYCVerified {
			t.Fatalf("unverified draft: %+v %v", unverified, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO local_verticals.owner_verifications (tenant_id,country,owner_identity_id,status,evidence_reference,verified_by_identity_id,verified_at,valid_until) VALUES ($1,'IN',$2,'VERIFIED','kyc-evidence-renewed',$3,$4,$4::timestamptz+interval '365 days')`, localTenantOne, localOwner, localVerifier, now); err != nil {
			t.Fatal(err)
		}
		published, _, err := restarted.PublishHome(owner, "home-new-authority-publish-01", unverified.ID, unverified.Revision)
		if err != nil || !published.KYCVerified || published.Status != "ACTIVE" {
			t.Fatalf("fresh verification not applied: %+v %v", published, err)
		}
	})

	t.Run("expiration is authoritative without retention", func(t *testing.T) {
		now = classified.ExpiresAt
		for _, status := range []string{"PENDING_REVIEW", "REMOVED"} {
			if _, err := pool.Exec(ctx, `UPDATE local_verticals.classified_listings SET status=$2 WHERE id=$1`, classified.ID, status); err != nil {
				t.Fatal(err)
			}
			if _, _, err := restarted.RepostClassified(owner, "classified-moderated-repost01", classified.ID); !errors.Is(err, ErrConflict) {
				t.Fatalf("expired %s bypassed moderation: %v", status, err)
			}
		}
		if _, err := pool.Exec(ctx, `UPDATE local_verticals.classified_listings SET status='PUBLISHED' WHERE id=$1`, classified.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := restarted.RevealContact(buyer, classified.ID, ContactRequest{Channel: "PHONE", Consent: true}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("expired contact disclosed before retention: %v", err)
		}
		if _, err := restarted.Classified(buyer, classified.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expired listing visible before retention: %v", err)
		}
		expired, err := restarted.Classified(owner, classified.ID)
		if err != nil || expired.Status != "EXPIRED" {
			t.Fatalf("owner expiration state: %+v %v", expired, err)
		}
		reposted, _, err := restarted.RepostClassified(owner, "classified-moderated-repost01", classified.ID)
		if err != nil || reposted.Status != "PUBLISHED" || !reposted.ExpiresAt.After(now) {
			t.Fatalf("expired publication cannot repost: %+v %v", reposted, err)
		}
	})
	t.Run("owner edits and withdrawal preserve authority", func(t *testing.T) {
		current, err := restarted.Home(owner, home.ID)
		if err != nil {
			t.Fatal(err)
		}
		input := homeRequest
		input.Title = "Owner corrected garden villa"
		if _, _, err := restarted.EditHome(buyer, "home-edit-foreign-pg-key", home.ID, current.Revision, input); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign edit: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE local_verticals.owner_verifications SET status='REVOKED' WHERE owner_identity_id=$1`, owner.Subject); err != nil {
			t.Fatal(err)
		}
		if _, _, err := restarted.EditHome(owner, "home-edit-revoked-pg-key", home.ID, current.Revision, input); !errors.Is(err, ErrForbidden) {
			t.Fatalf("revoked active edit: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE local_verticals.owner_verifications SET status='VERIFIED',valid_until=$2 WHERE owner_identity_id=$1`, owner.Subject, now.Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		edited, replay, err := restarted.EditHome(owner, "home-edit-success-pg-key", home.ID, current.Revision, input)
		if err != nil || replay || edited.Revision != current.Revision+1 || edited.Title != input.Title {
			t.Fatalf("home edit: %+v %v %v", edited, replay, err)
		}
		if _, replay, err := restarted.EditHome(owner, "home-edit-success-pg-key", home.ID, current.Revision, input); err != nil || !replay {
			t.Fatalf("home replay: %v %v", replay, err)
		}
		if _, _, err := restarted.EditHome(owner, "home-edit-stale-pg-key", home.ID, current.Revision, input); !errors.Is(err, ErrConflict) {
			t.Fatalf("stale edit: %v", err)
		}
		closed, _, err := restarted.WithdrawHome(owner, "home-withdraw-success-pg", home.ID, edited.Revision)
		if err != nil || closed.Status != "CLOSED" {
			t.Fatalf("home withdrawal: %+v %v", closed, err)
		}
		if _, err := restarted.Home(buyer, home.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("withdrawn home public: %v", err)
		}
		if _, _, err := restarted.Inquire(buyer, "closed-home-inquiry-key", home.ID, "Cannot contact a withdrawn home"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("withdrawn inquiry: %v", err)
		}
		ad, err := restarted.Classified(owner, classified.ID)
		if err != nil {
			t.Fatal(err)
		}
		oldExpiry := ad.ExpiresAt
		request := classifiedRequest
		request.Contact = ""
		request.Title = "Owner corrected dining table"
		if _, err := pool.Exec(ctx, `UPDATE local_verticals.classified_listings SET status='PENDING_REVIEW',report_count=3 WHERE id=$1`, ad.ID); err != nil {
			t.Fatal(err)
		}
		changed, _, err := restarted.EditClassified(owner, "ad-edit-success-pg-key", ad.ID, ad.Revision, request)
		if err != nil || changed.Status != "PENDING_REVIEW" || changed.ReportCount != 3 || !changed.ExpiresAt.Equal(oldExpiry) {
			t.Fatalf("ad edit escaped review/expiry: %+v %v", changed, err)
		}
		var afterContact []byte
		if err := pool.QueryRow(ctx, `SELECT encrypted_contact FROM local_verticals.classified_listings WHERE id=$1`, ad.ID).Scan(&afterContact); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterContact, ciphertext) {
			t.Fatal("blank optional contact changed encrypted contact")
		}
		withdrawn, _, err := restarted.WithdrawClassified(owner, "ad-withdraw-success-pg", ad.ID, changed.Revision)
		if err != nil || withdrawn.Status != "WITHDRAWN" || len(withdrawn.AllowedActions) != 0 {
			t.Fatalf("ad withdraw: %+v %v", withdrawn, err)
		}
		if _, _, err := restarted.RepostClassified(owner, "ad-withdraw-repost-pg-key", ad.ID); !errors.Is(err, ErrConflict) {
			t.Fatalf("withdrawn ad repost: %v", err)
		}
		if _, err := restarted.RevealContact(buyer, ad.ID, ContactRequest{Channel: "PHONE", Consent: true}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("withdrawn contact: %v", err)
		}
		if _, replay, err := restarted.WithdrawClassified(owner, "ad-withdraw-success-pg", ad.ID, changed.Revision); err != nil || !replay {
			t.Fatalf("withdraw replay: %v %v", replay, err)
		}
	})

}
