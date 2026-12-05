//go:build integration

package ownerauthority

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/localverticals"
)

func TestPostgresHostedOwnerAuthorityPublicationScopeRestartRevocationAndExpiry(t *testing.T) {
	databaseURL := os.Getenv("OWNER_VERIFICATION_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("OWNER_VERIFICATION_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS local_verticals CASCADE`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../../migrations/platform/000006_phase5_roles.up.sql", "../../migrations/platform/000008_admin_roles.up.sql", "../../migrations/local_verticals/000001_local_verticals.up.sql", "../../migrations/local_verticals/000002_durable_marketplace_runtime.up.sql", "../../migrations/local_verticals/000003_admin_publisher_grant.up.sql", "../../migrations/local_verticals/000004_owner_workflows.up.sql", "../../migrations/local_verticals/000005_hosted_owner_authority.up.sql", "../../migrations/local_verticals/000006_paid_listing_plans.up.sql", "../../migrations/local_verticals/000007_owner_withdrawal.up.sql", "../../migrations/local_verticals/000008_public_home_geo.up.sql"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(data)); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
	}
	now := time.Date(2026, 11, 4, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	repository, _ := NewPostgresRepository(pool)
	provider := &fakeProvider{clock: clock}
	authority, _ := NewService(repository, provider, clock)
	if err := authority.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", Subject: uuid.NewString()}
	if _, err := pool.Exec(ctx, `INSERT INTO local_verticals.policies(tenant_id,country,version,currency,estimator_version,review_terms,classified_lifetime_seconds,feature_lifetime_seconds,report_review_threshold,updated_at) VALUES($1,'IN','owner-test-v1','INR','asking-price-v1','{}',2592000,604800,2,$2)`, scope.TenantID, now); err != nil {
		t.Fatal(err)
	}
	homes, err := localverticals.NewPostgresService(pool, clock, []byte(strings.Repeat("t", 32)))
	if err != nil {
		t.Fatal(err)
	}
	owner := localverticals.Actor{TenantID: scope.TenantID, Country: scope.Country, Subject: scope.Subject, Roles: []string{"CUSTOMER"}}
	buyer := owner
	buyer.Subject = uuid.NewString()
	draft, _, err := homes.CreateHome(owner, "owner-home-draft-key01", localverticals.HomeListingRequest{Title: "Verified owner home", PropertyType: "APARTMENT", Purpose: "RENT", Locality: "Chennai", Latitude: 13.08, Longitude: 80.27, AreaSqFt: 900, Bedrooms: 2, Price: localverticals.Money{AmountMinor: 2500000, Currency: "INR"}, Amenities: []string{"PARKING"}, MediaAssetIDs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := homes.PublishHome(owner, "owner-home-unverified01", draft.ID, draft.Revision); !errors.Is(err, localverticals.ErrForbidden) {
		t.Fatalf("unverified owner published: %v", err)
	}
	pending, err := authority.Start(ctx, scope, "owner-provider-session01", "Asha Example")
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM local_verticals.owner_verifications WHERE tenant_id=$1 AND owner_identity_id=$2`, scope.TenantID, scope.Subject).Scan(&count); err != nil || count != 0 {
		t.Fatalf("pending session granted verification: %d %v", count, err)
	}
	verifyResult(provider, now, "Asha Example")
	provider.result.SubjectID = uuid.NewString()
	if _, err := authority.Refresh(ctx, scope, pending.ID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("mismatched provider identity: %v", err)
	}
	provider.result.SubjectID = scope.Subject
	verified, err := authority.Refresh(ctx, scope, pending.ID)
	if err != nil || verified.Status != "VERIFIED" {
		t.Fatalf("trusted attestation: %+v %v", verified, err)
	}
	oldProviderResult := provider.result
	var status, sessionID, reference string
	var verifier *string
	var until time.Time
	if err := pool.QueryRow(ctx, `SELECT status,provider_session_id::text,evidence_reference,verified_by_identity_id::text,valid_until FROM local_verticals.owner_verifications WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3`, scope.TenantID, scope.Country, scope.Subject).Scan(&status, &sessionID, &reference, &verifier, &until); err != nil {
		t.Fatal(err)
	}
	if status != "VERIFIED" || sessionID != pending.ID || reference != verified.Reference || verifier != nil || !until.Equal(*verified.VerifiedUntil) {
		t.Fatal("provider identity was not recorded honestly and atomically")
	}
	var stored string
	if err := pool.QueryRow(ctx, `SELECT row_to_json(s)::text FROM local_verticals.owner_verification_sessions s WHERE id=$1`, pending.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "Asha") || strings.Contains(stored, "https://") || strings.Contains(stored, "national_identity") {
		t.Fatalf("raw identity or hosted capability persisted: %s", stored)
	}
	published, _, err := homes.PublishHome(owner, "owner-home-publish-key01", draft.ID, draft.Revision)
	if err != nil || published.Status != "ACTIVE" || !published.KYCVerified {
		t.Fatalf("trusted owner could not publish: %+v %v", published, err)
	}
	if _, err := homes.Home(buyer, published.ID); err != nil {
		t.Fatalf("valid owner listing hidden: %v", err)
	}
	restartedRepository, _ := NewPostgresRepository(pool)
	restarted, _ := NewService(restartedRepository, provider, clock)
	if current, err := restarted.Current(ctx, scope); err != nil || current.ID != pending.ID || current.Status != "VERIFIED" {
		t.Fatalf("restart current: %+v %v", current, err)
	}
	for _, other := range []Scope{{TenantID: uuid.NewString(), Country: scope.Country, Subject: scope.Subject}, {TenantID: scope.TenantID, Country: "NG", Subject: scope.Subject}, {TenantID: scope.TenantID, Country: scope.Country, Subject: uuid.NewString()}} {
		if _, err := restarted.Refresh(ctx, other, pending.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign verification read: %v", err)
		}
	}
	provider.result = Result{}
	newer, err := restarted.Start(ctx, scope, "owner-provider-renew-key01", "Asha Example")
	if err != nil {
		t.Fatal(err)
	}
	verifyResult(provider, now, "Asha Example")
	provider.result.AttestationReference = "attestation-owner-renewed"
	if _, err := restarted.Refresh(ctx, scope, newer.ID); err != nil {
		t.Fatal(err)
	}
	newProviderResult := provider.result
	provider.result = oldProviderResult
	provider.result.Status = "REVOKED"
	if _, err := restarted.Refresh(ctx, scope, pending.ID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT status,provider_session_id::text FROM local_verticals.owner_verifications WHERE tenant_id=$1 AND owner_identity_id=$2`, scope.TenantID, scope.Subject).Scan(&status, &sessionID); err != nil || status != "VERIFIED" || sessionID != newer.ID {
		t.Fatalf("old session revoked newer attestation: %s %s %v", status, sessionID, err)
	}
	provider.result = newProviderResult
	provider.result.Status = "REVOKED"
	now = now.Add(2 * time.Minute)
	if count, err := restarted.Reconcile(ctx, 100); err != nil || count != 1 {
		t.Fatalf("background provider revocation: %d %v", count, err)
	}
	if _, err := homes.Home(buyer, published.ID); !errors.Is(err, localverticals.ErrNotFound) {
		t.Fatalf("revoked listing remained public: %v", err)
	}
	page, err := homes.SearchHomes(buyer, localverticals.HomeSearch{})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("revoked listing remained searchable: %+v %v", page, err)
	}
	provider.result = Result{}
	renewed, err := restarted.Start(ctx, scope, "owner-provider-third-key01", "Asha Example")
	if err != nil {
		t.Fatal(err)
	}
	verifyResult(provider, now, "Asha Example")
	if _, err := restarted.Refresh(ctx, scope, renewed.ID); err != nil {
		t.Fatal(err)
	}
	legacyOwner := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO local_verticals.owner_verifications(tenant_id,country,owner_identity_id,status,evidence_reference,verified_by_identity_id,verified_at) VALUES($1,'IN',$2,'VERIFIED','historical-no-validity',$3,$4)`, scope.TenantID, legacyOwner, uuid.NewString(), now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := homes.Home(buyer, published.ID); !errors.Is(err, localverticals.ErrNotFound) {
		t.Fatalf("expired attestation allowed public read before cleanup: %v", err)
	}
	if count, err := restarted.Expire(ctx, 100); err != nil || count < 2 {
		t.Fatalf("expiry recovery count=%d err=%v", count, err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM local_verticals.owner_verifications WHERE tenant_id=$1 AND owner_identity_id=$2`, scope.TenantID, legacyOwner).Scan(&status); err != nil || status != "EXPIRED" {
		t.Fatalf("legacy boolean gained invented validity: %s %v", status, err)
	}
	if current, err := restarted.Current(ctx, scope); err != nil || current.Status != "EXPIRED" {
		t.Fatalf("expired current: %+v %v", current, err)
	}
	rollback, err := os.ReadFile("../../migrations/local_verticals/000005_hosted_owner_authority.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(rollback)); err == nil {
		t.Fatal("rollback removed owner attestation history")
	}
	_, _ = pool.Exec(ctx, `RESET ROLE`)
}
