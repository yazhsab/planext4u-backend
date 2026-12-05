//go:build integration

// Package integrationfixture installs synthetic governed business facts for
// cross-module PostgreSQL acceptance gates. It never runs in production.
package integrationfixture

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/organization"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

func Database(t *testing.T, key string) (context.Context, *pgxpool.Pool) {
	t.Helper()
	return database(t, key, "", 0)
}

// DatabaseBeforeVersion preserves coverage of retired privileges on a disposable predecessor.
func DatabaseBeforeVersion(t *testing.T, key, service string, version int64) (context.Context, *pgxpool.Pool) {
	t.Helper()
	return database(t, key, service, version)
}

func database(t *testing.T, key, service string, version int64) (context.Context, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv(key)
	if dsn == "" {
		t.Skip(key + " is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	all, err := migrations.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	if service != "" {
		all = slices.DeleteFunc(all, func(m migrations.Migration) bool { return m.Service == service && m.Version >= version })
	}
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(c.Conn())
	err = runner.Up(ctx, all, "all")
	c.Release()
	if err != nil {
		t.Fatal(err)
	}
	return ctx, pool
}

// CreditSupplier obtains all amounts from the source factory, then exercises
// the actual restricted production accrual API twice across independent calls.
func CreditSupplier(t *testing.T, ctx context.Context, pool *pgxpool.Pool, scope settlementsource.Scope, kind, reference string, now time.Time) (settlementsource.Entry, settlementsource.Snapshot) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); err != nil {
		t.Fatal(err)
	}
	e, err := settlementsource.LoadSupplierPayable(ctx, tx, scope, kind, reference)
	if err != nil {
		t.Fatal("source payable", err)
	}
	tx.Rollback(ctx)
	if _, err = pool.Exec(ctx, `INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at) VALUES($1,$2,'synthetic-settlement-policy',60,60,60,0,0,0,$3) ON CONFLICT(tenant_id,country) DO NOTHING`, scope.TenantID, scope.Country, now); err != nil {
		t.Fatal(err)
	}
	cfg := pool.Config()
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, er := c.Exec(ctx, `SET ROLE planext4u_fulfillment_runtime`)
		return er
	}
	runtime, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	service, err := fulfillment.NewPostgresService(runtime, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	service.SetPayoutFundingValidator(settlementsource.Validate)
	actor := fulfillment.Actor{TenantID: scope.TenantID, Country: scope.Country, Subject: uuid.NewString(), Roles: []string{"SETTLEMENT_WORKER"}}
	produced, payable, err := service.SeedSupplierSettlement(ctx, actor, scope.AccountID, kind, reference)
	if err != nil || !payable || produced.Net.AmountMinor != e.NetMinor {
		t.Fatal("production supplier accrual rejected original source", produced, payable, err)
	}
	again, payable, err := service.SeedSupplierSettlement(ctx, actor, scope.AccountID, kind, reference)
	if err != nil || !payable || again.ID != produced.ID {
		t.Fatal("supplier accrual replay changed debt", again, payable, err)
	}
	e.ID = produced.ID
	tx, err = runtime.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	proof, err := settlementsource.Validate(ctx, tx, scope, []settlementsource.Entry{e})
	if err != nil {
		t.Fatal("source validation", err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return e, proof
}

func SupplierAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool, clock func() time.Time, tenant, customer, payee, kind string) (*supplierterms.Service, supplierterms.Authorization, supplierterms.PolicyInput) {
	t.Helper()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, subject := range []string{customer, payee} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3) ON CONFLICT(id) DO NOTHING`, subject, tenant, clock())
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, subject, []string{"CUSTOMER", "VENDOR"}[i], clock())
	}
	exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Synthetic approved supplier','PRODUCT','Fixture',true,$4,$4) ON CONFLICT(tenant_id,country,vendor_identity_id) DO NOTHING`, uuid.NewString(), tenant, payee, clock())
	orgh, err := organization.NewService(pool, clock)
	if err != nil {
		t.Fatal(err)
	}
	a := organization.Authorization{TenantID: tenant, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent supplier policy acceptance fixture", GlobalAuthority: true}
	apply := func(target string, in organization.GeographyInput) {
		t.Helper()
		a.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(in)
		if e := orgh.Apply(ctx, a, organization.CreateGeography, target, raw); e != nil {
			t.Fatal(e)
		}
	}
	hq, country, state, city := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	apply(hq, organization.GeographyInput{ID: hq, Kind: "HQ", Name: "HQ"})
	apply(country, organization.GeographyInput{ID: country, Kind: "COUNTRY", Code: "IN", ParentID: hq, Name: "India"})
	apply(state, organization.GeographyInput{ID: state, Kind: "STATE", Code: "TN", ParentID: country, Name: "Tamil Nadu", ZoneCode: "SOUTH"})
	apply(city, organization.GeographyInput{ID: city, Kind: "CITY", Code: "CHENNAI", ParentID: state, Name: "Chennai", PostalCodes: []string{"600001"}})
	geo, err := commercialgeo.NewService(pool, clock)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(commercialgeo.VendorReachInput{ApplicationRevision: 1, Tier: "PAN_INDIA_DIAMOND", CityID: city, Coordinates: commercialgeo.Coordinates{}, EvidenceReference: "fixture:independently-approved-origin", ValidUntil: clock().Add(48 * time.Hour)})
	if err = geo.Apply(ctx, commercialgeo.Authorization{ChangeID: uuid.NewString(), TenantID: tenant, Country: "IN", RequestedBy: a.RequestedBy, ApprovedBy: a.ApprovedBy, Reason: a.Reason}, commercialgeo.SetVendorReach, payee, raw); err != nil {
		t.Fatal(err)
	}
	service, err := supplierterms.NewService(pool, clock)
	if err != nil {
		t.Fatal(err)
	}
	auth := supplierterms.Authorization{ChangeID: uuid.NewString(), TenantID: tenant, Country: "IN", RequestedBy: a.RequestedBy, ApprovedBy: a.ApprovedBy, Reason: a.Reason}
	policy := supplierterms.PolicyInput{Version: "supplier-agreement-v1", SourceKind: kind, Currency: "INR", GrossBasis: map[string]string{"FOOD": "ITEM_SUBTOTAL", "BOOKING": "FULL_SERVICE_PRICE"}[kind], TaxTreatment: supplierterms.NoSupplierWithholding, TierRates: []supplierterms.TierRate{{Tier: "PAN_INDIA_DIAMOND", CommissionBasisPoints: 1000}}, Active: true}
	PublishSupplier(t, ctx, service, auth, policy)
	return service, auth, policy
}
func PublishSupplier(t *testing.T, ctx context.Context, s *supplierterms.Service, a supplierterms.Authorization, p supplierterms.PolicyInput) {
	t.Helper()
	raw, _ := json.Marshal(p)
	if err := s.Apply(ctx, a, supplierterms.PublishPolicy, uuid.NewString(), raw); err != nil {
		t.Fatal(err)
	}
}
