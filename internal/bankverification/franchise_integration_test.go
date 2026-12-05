//go:build integration

package bankverification

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresFranchiseHostedDestinationRequiresCurrentLicensedIdentity(t *testing.T) {
	url := os.Getenv("FRANCHISE_BANK_DATABASE_TEST_URL")
	if url == "" {
		t.Skip("FRANCHISE_BANK_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	err = runner.Up(ctx, all, "all")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	tenant, holder, center, license := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	if _, err = pool.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, holder, tenant, now); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO fulfillment.franchise_centers(id,tenant_id,country,tier,name,postal_codes,radius_meters,created_at) VALUES($1,$2,'IN','MASTER','Verified franchise fixture','{600001}',200000,$3)`, center, tenant, now); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO fulfillment.franchise_licenses(id,tenant_id,country,center_id,holder_id,valid_from,verification_reference,approved_by,created_at) VALUES($1,$2,'IN',$3,$4,$5,'verified-license-test',$6,$5)`, license, tenant, center, holder, now.Add(-time.Hour), uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	config, _ := pgxpool.ParseConfig(url)
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, "SET ROLE planext4u_bankverification_runtime")
		return e
	}
	restricted, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer restricted.Close()
	repository, _ := NewPostgresRepository(restricted)
	_, provider, _, _ := bankFixture(t)
	provider.now = func() time.Time { return now }
	service, _ := NewServiceWithFranchiseEligibility(repository, provider, repository, func() time.Time { return now })
	scope := Scope{TenantID: tenant, Country: "IN", Subject: holder, Role: "FRANCHISE"}
	if err = service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err := service.Start(ctx, scope, "licensed-franchise-bank-001", "Verified Holder")
	if err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	result := provider.values[pending.ID]
	result.DestinationReference = "beneficiary-franchise-verified"
	provider.values[pending.ID] = result
	provider.status = "VERIFIED"
	provider.mu.Unlock()
	restarted, _ := NewServiceWithFranchiseEligibility(repository, provider, repository, func() time.Time { return now })
	verified, err := restarted.Refresh(ctx, scope, pending.ID)
	if err != nil || verified.Account == nil {
		t.Fatalf("verified bank: %+v %v", verified, err)
	}
	var token, actualHolder string
	if err = pool.QueryRow(ctx, `SELECT destination_reference,subject_id::text FROM bankverification.franchise_destinations WHERE id=$1 AND tenant_id=$2 AND country='IN'`, pending.ID, tenant).Scan(&token, &actualHolder); err != nil || token != result.DestinationReference || actualHolder != holder {
		t.Fatalf("unbound provider evidence %s %s %v", token, actualHolder, err)
	}
	wrong := scope
	wrong.Subject = uuid.NewString()
	if _, err = restarted.Start(ctx, wrong, "unlicensed-franchise-001", "Another Holder"); !errors.Is(err, ErrForbidden) {
		t.Fatal("unlicensed holder", err)
	}
	wrong = scope
	wrong.Role = "VENDOR"
	if _, err = restarted.Resolve(ctx, wrong, verified.Account.Reference, "Verified Holder"); !errors.Is(err, ErrUnverified) {
		t.Fatal("role evidence leaked", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, holder, now); err != nil {
		t.Fatal(err)
	}
	if _, err = restarted.Current(ctx, scope); !errors.Is(err, ErrForbidden) {
		t.Fatal("disabled identity", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE identity.identities SET disabled_at=NULL WHERE id=$1`, holder); err != nil {
		t.Fatal(err)
	}
	provider.status = "REJECTED"
	if _, err = restarted.Refresh(ctx, scope, pending.ID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM bankverification.franchise_destinations WHERE id=$1`, pending.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("revoked provider proof remains payable", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE fulfillment.franchise_licenses SET valid_until=$2 WHERE id=$1`, license, now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err = restarted.Current(ctx, scope); !errors.Is(err, ErrForbidden) {
		t.Fatal("revoked licence", err)
	}
}
