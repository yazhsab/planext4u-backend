//go:build integration

package supply_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

func TestPostgresVendorPromotionDraftsAreScopedAndUseCurrentApproval(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "VENDOR_PROMOTION_DRAFT_DATABASE_TEST_URL")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	cfg := root.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.ConnConfig.RuntimeParams["application_name"] = "vendor-promotion-draft-test"
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE planext4u_supply_runtime`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s, err := supply.NewPostgresService(pool, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.EnablePromotionNewActivity(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	in := supply.Actor{TenantID: uuid.NewString(), Country: "IN", Subject: uuid.NewString(), Roles: []string{"VENDOR"}}
	ng := in
	ng.Country = "NG"
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,clock_timestamp())`, in.Subject, in.TenantID)
	key := "synthetic-same-country-promotion-key"
	p := supply.Promotion{Title: "Synthetic proposal", Kind: "BOOST", Budget: supply.Money{AmountMinor: 1000, Currency: "INR"},
		StartsAt: now, EndsAt: now.Add(time.Hour), Status: "ACTIVE", Impressions: 50, Conversions: 40}
	if _, _, err = s.UpsertPromotion(in, key, p); !errors.Is(err, supply.ErrForbidden) {
		t.Fatal("unapproved vendor could save a draft", err)
	}
	for _, a := range []supply.Actor{in, ng} {
		exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at)
			VALUES($1,$2,$3,$4,1,'APPROVED','Synthetic vendor','SOLE_PROPRIETOR','Synthetic owner',true,clock_timestamp(),clock_timestamp())`,
			uuid.NewString(), a.TenantID, a.Country, a.Subject)
	}
	first, replay, err := s.UpsertPromotion(in, key, p)
	if err != nil || replay || first.Status != "DRAFT" || first.Impressions != 0 || first.Conversions != 0 {
		t.Fatal("first draft trusted caller-supplied status/counters", first.Status, replay, err)
	}
	ngInput := p
	ngInput.Budget.Currency = "NGN"
	second, replay, err := s.UpsertPromotion(ng, key, ngInput)
	if err != nil || replay || second.ID == first.ID || second.Status != "DRAFT" {
		t.Fatal("same command key in another country collided", replay, err)
	}
	exec(`UPDATE supply.vendor_applications SET status='REJECTED',verified=false WHERE tenant_id=$1 AND vendor_identity_id=$2 AND country='IN'`, in.TenantID, in.Subject)
	if _, _, err = s.UpsertPromotion(in, "synthetic-fresh-after-revocation", p); !errors.Is(err, supply.ErrForbidden) {
		t.Fatal("new draft accepted after approval withdrawal", err)
	}
	restarted, _ := supply.NewPostgresService(pool, time.Now)
	if err = restarted.EnablePromotionNewActivity(ctx); err != nil {
		t.Fatal(err)
	}
	old, replay, err := restarted.UpsertPromotion(in, key, p)
	if err != nil || !replay || old.ID != first.ID {
		t.Fatal("original acknowledged command lost across restart", replay, err)
	}
	conflict := p
	conflict.Title = "Different proposal"
	if _, _, err = restarted.UpsertPromotion(in, key, conflict); !errors.Is(err, supply.ErrIdempotencyConflict) {
		t.Fatal("changed command bypassed receipt fingerprint", err)
	}

	// A due deletion is checked using database time after the application row
	// wait. Capture a real waiter before releasing the row.
	lock, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(ctx)
	if _, err = lock.Exec(ctx, `SELECT id FROM supply.vendor_applications WHERE tenant_id=$1 AND vendor_identity_id=$2 AND country='NG' FOR UPDATE`, ng.TenantID, ng.Subject); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
		VALUES($1,$2,'SCHEDULED',clock_timestamp(),clock_timestamp()+interval '750 milliseconds')`, uuid.NewString(), ng.Subject)
	done := make(chan error, 1)
	go func() {
		_, _, err := restarted.UpsertPromotion(ng, "synthetic-due-after-row-wait", ngInput)
		done <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	var waiting bool
	for !waiting && time.Now().Before(deadline) {
		if err = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database()
			AND application_name='vendor-promotion-draft-test' AND wait_event_type='Lock'
			AND query LIKE '%FROM supply.vendor_applications%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if !waiting {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if !waiting {
		t.Fatal("no actual application row waiter observed")
	}
	exec(`SELECT pg_sleep(GREATEST(0,EXTRACT(EPOCH FROM (effective_at-clock_timestamp())))) FROM identity.account_deletion_requests WHERE identity_id=$1`, ng.Subject)
	if err = lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; !errors.Is(err, supply.ErrForbidden) {
		t.Fatal("due account created a new draft after the row wait", err)
	}
	old, replay, err = restarted.UpsertPromotion(ng, key, ngInput)
	if err != nil || !replay || old.ID != second.ID {
		t.Fatal("closure rewrote the existing durable receipt", replay, err)
	}
	var count int
	err = root.QueryRow(ctx, `SELECT count(*) FROM supply.promotions WHERE tenant_id=$1 AND vendor_identity_id=$2 AND status='DRAFT' AND impressions=0 AND conversions=0`, in.TenantID, in.Subject).Scan(&count)
	if err != nil || count != 2 {
		t.Fatal("wrong number of retained country drafts", count, err)
	}
}
