//go:build integration

package promotions

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresGovernedPromotionsRequirePublishedRevisionLiveGuardAndStablePurchasedAuthority(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "GOVERNED_PROMOTIONS_DATABASE_TEST_URL")
	rolePool := func(role string) *pgxpool.Pool {
		t.Helper()
		c := root.Config().Copy()
		c.MaxConns = 1
		c.MinConns = 0
		c.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, e := c.Exec(ctx, "SET ROLE "+role); return e }
		p, e := pgxpool.NewWithConfig(ctx, c)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	owner := rolePool("planext4u_admin_runtime")
	reader := rolePool("planext4u_commerce_runtime")
	s, _ := NewService(owner, func() time.Time { return time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC) })
	r, _ := NewService(reader, time.Now)
	if e := s.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	if e := r.ReaderReady(ctx); e != nil {
		t.Fatal(e)
	}
	if e := r.Ready(ctx); e == nil {
		t.Fatal("commerce reader obtained publication authority")
	}
	if e := s.LegacyReady(ctx); e != nil {
		t.Fatal("empty installation lost legacy compatibility", e)
	}
	for _, permission := range []struct {
		revoke, restore string
		reader          bool
	}{
		{`REVOKE UPDATE ON commerce.promotion_campaign_heads FROM planext4u_admin_runtime`, `GRANT UPDATE ON commerce.promotion_campaign_heads TO planext4u_admin_runtime`, false},
		{`REVOKE SELECT ON commerce.promotion_publication_scopes FROM planext4u_commerce_runtime`, `GRANT SELECT ON commerce.promotion_publication_scopes TO planext4u_commerce_runtime`, true},
		{`ALTER TABLE commerce.checkout_place_intents DISABLE TRIGGER promotion_checkout_authorization`, `ALTER TABLE commerce.checkout_place_intents ENABLE TRIGGER promotion_checkout_authorization`, true},
	} {
		if _, e := root.Exec(ctx, permission.revoke); e != nil {
			t.Fatal(e)
		}
		var e error
		if permission.reader {
			e = r.ReaderReady(ctx)
		} else {
			e = s.Ready(ctx)
		}
		if _, restore := root.Exec(ctx, permission.restore); restore != nil {
			t.Fatal(restore)
		}
		if e == nil {
			t.Fatal("required promotion authority was not checked", permission.revoke)
		}
	}
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	down, e := os.ReadFile(filepath.Join(migrationRoot, "commerce/000013_governed_discount_campaigns.down.sql"))
	if e != nil {
		t.Fatal(e)
	}
	up, e := os.ReadFile(filepath.Join(migrationRoot, "commerce/000013_governed_discount_campaigns.up.sql"))
	if e != nil {
		t.Fatal(e)
	}
	tx, e := root.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(ctx, string(down)); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(ctx, string(up)); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	if e = s.Ready(ctx); e != nil {
		t.Fatal("restored grants", e)
	}
	scope := Scope{uuid.NewString(), "IN"}
	id := uuid.NewString()
	n := time.Now().UTC().Truncate(time.Microsecond)
	terms := Terms{Code: "LOCAL10", Title: "Synthetic checkout discount", Currency: "INR", MinimumSubtotalMinor: 10000, DiscountBasisPoints: 1000, MaximumDiscountMinor: 5000, StartsAt: n.Add(-time.Hour), EndsAt: n.Add(time.Hour)}
	auth := func() Authorization {
		return Authorization{scope, uuid.NewString(), "synthetic-requester", "synthetic-reviewer", "Independently reviewed discount terms"}
	}
	var allowed atomic.Bool
	allowed.Store(true)
	guard := func(ctx context.Context, tx pgx.Tx) error {
		var now time.Time
		if e := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
			return e
		}
		if !allowed.Load() {
			return ErrForbidden
		}
		return nil
	}
	apply := func(a Authorization, action string, payload any) error {
		t.Helper()
		raw, _ := json.Marshal(payload)
		return s.Apply(ctx, a, action, id, raw, guard)
	}
	draftAuth := auth()
	draft := DraftInput{0, terms}
	if e = apply(draftAuth, Upsert, draft); e != nil {
		t.Fatal(e)
	}
	if _, e = r.Published(ctx, scope, terms.Code); !errors.Is(e, ErrInactive) {
		t.Fatal("draft became a discount", e)
	}
	list, e := s.List(ctx, scope, "", 10)
	if e != nil || len(list.Items) != 1 {
		t.Fatal(list, e)
	}
	row := list.Items[0]
	if row.Revision != 1 || row.Published != nil {
		t.Fatal(row)
	}
	publish := PublishInput{row.Revision, row.DraftRevision, row.DraftFingerprint}
	self := auth()
	self.ApprovedBy = self.RequestedBy
	if e = apply(self, Activate, publish); !errors.Is(e, ErrForbidden) {
		t.Fatal("self publication", e)
	}
	pubAuth := auth()
	if e = apply(pubAuth, Activate, publish); e != nil {
		t.Fatal(e)
	}
	original, e := r.Published(ctx, scope, terms.Code)
	if e != nil || original.Revision != 2 || original.DraftRevision != 1 {
		t.Fatal(original, e)
	}
	if value, e := Discount(scope, original.Terms, 20000); e != nil || value != 2000 {
		t.Fatal(value, e)
	}
	// Exact acknowledged replay needs no live authorization or mutable version.
	allowed.Store(false)
	if e = apply(pubAuth, Activate, publish); e != nil {
		t.Fatal("lost ACK replay", e)
	}
	allowed.Store(true)
	foreign := scope
	foreign.TenantID = uuid.NewString()
	if _, e = r.Published(ctx, foreign, terms.Code); !errors.Is(e, ErrInactive) {
		t.Fatal("cross-scope code", e)
	}
	for _, query := range []string{`SELECT terms FROM commerce.promotion_campaign_versions LIMIT 0`, `SELECT requested_by FROM commerce.promotion_campaign_commands LIMIT 0`, `UPDATE commerce.promotion_campaign_heads SET revision=revision+1 WHERE false`} {
		if _, e = reader.Exec(ctx, query); e == nil {
			t.Fatal("commerce acquired private writer access", query)
		}
	}
	// Editing a draft preserves the already published version until approval.
	terms.DiscountBasisPoints = 2000
	if e = apply(auth(), Upsert, DraftInput{2, terms}); e != nil {
		t.Fatal(e)
	}
	current, e := r.Published(ctx, scope, terms.Code)
	if e != nil || current != original {
		t.Fatal("draft changed purchased discount", current, e)
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, _ := json.Marshal(DraftInput{3, terms})
			if e := s.Apply(ctx, auth(), Upsert, id, raw, guard); e == nil {
				winners.Add(1)
			} else if !errors.Is(e, ErrConflict) {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatal("concurrent revision", winners.Load())
	}
	list, e = s.List(ctx, scope, "", 1)
	if e != nil || len(list.Items) != 1 {
		t.Fatal(list, e)
	}
	row = list.Items[0]
	if e = apply(auth(), Activate, PublishInput{row.Revision, row.DraftRevision, row.DraftFingerprint}); e != nil {
		t.Fatal(e)
	}
	replacement, e := r.Published(ctx, scope, terms.Code)
	if e != nil || replacement.Fingerprint == original.Fingerprint || replacement.Terms.DiscountBasisPoints != 2000 {
		t.Fatal(replacement, e)
	}
	validate := func(v Authority) error {
		tx, e := reader.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if e != nil {
			return e
		}
		defer tx.Rollback(ctx)
		return r.ValidateInTransaction(ctx, tx, scope, v)
	}
	if e = validate(original); !errors.Is(e, ErrConflict) {
		t.Fatal("new purchase accepted stale publication", e)
	}
	if e = validate(replacement); e != nil {
		t.Fatal(e)
	}
	// A real source writer must wait for the new-authorization read transaction.
	hold, e := reader.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		t.Fatal(e)
	}
	if e = r.ValidateInTransaction(ctx, hold, scope, replacement); e != nil {
		t.Fatal(e)
	}
	list, _ = s.List(ctx, scope, "", 1)
	row = list.Items[0]
	done := make(chan error, 1)
	go func() { done <- apply(auth(), Pause, PauseInput{row.Revision}) }()
	waitForPromotionLock(t, ctx, root)
	if e = hold.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	if e = <-done; e != nil {
		t.Fatal(e)
	}
	if e = validate(replacement); !errors.Is(e, ErrInactive) {
		t.Fatal("paused authority", e)
	}
	list, _ = s.List(ctx, scope, "", 1)
	row = list.Items[0]
	// Same terms reactivated by a new approval create a new publication identity.
	if e = apply(auth(), Activate, PublishInput{row.Revision, row.DraftRevision, row.DraftFingerprint}); e != nil {
		t.Fatal(e)
	}
	reactivated, e := r.Published(ctx, scope, terms.Code)
	if e != nil || reactivated.Fingerprint == replacement.Fingerprint {
		t.Fatal("republish reused revoked identity", reactivated, e)
	}
	list, _ = s.List(ctx, scope, "", 1)
	row = list.Items[0]
	blocker, e := root.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = lock(ctx, blocker, scope, true); e != nil {
		t.Fatal(e)
	}
	go func() { done <- apply(auth(), Pause, PauseInput{row.Revision}) }()
	waitForPromotionLock(t, ctx, root)
	allowed.Store(false)
	if e = blocker.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	if e = <-done; !errors.Is(e, ErrForbidden) {
		t.Fatal("revoked guard crossed wait", e)
	}
	allowed.Store(true)
	if actual, e := r.Published(ctx, scope, terms.Code); e != nil || actual != reactivated {
		t.Fatal("denied mutation changed source", e)
	}
	if _, e = root.Exec(ctx, `REVOKE SELECT ON commerce.promotion_discount_authority FROM planext4u_commerce_runtime`); e != nil {
		t.Fatal(e)
	}
	if e = r.ReaderReady(ctx); e == nil {
		t.Fatal("readiness ignored grant outage")
	}
	if _, e = r.Published(ctx, scope, terms.Code); e == nil || errors.Is(e, ErrInactive) {
		t.Fatal("outage became empty offer", e)
	}
	if _, e = root.Exec(ctx, `GRANT SELECT ON commerce.promotion_discount_authority TO planext4u_commerce_runtime`); e != nil {
		t.Fatal(e)
	}
	if _, e = owner.Exec(ctx, `UPDATE commerce.promotion_campaign_versions SET fingerprint=repeat('0',64) WHERE campaign_id=$1`, id); e == nil {
		t.Fatal("immutable publication changed")
	}
	tx, e = root.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(ctx, string(down)); e == nil {
		t.Fatal("archival history rollback allowed")
	}
	_ = tx.Rollback(ctx)
}

func waitForPromotionLock(t *testing.T, ctx context.Context, root *pgxpool.Pool) {
	t.Helper()
	until := time.Now().Add(2 * time.Second)
	for time.Now().Before(until) {
		var waiting bool
		if e := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event='advisory' AND query LIKE '%pg_advisory_xact_lock%')`).Scan(&waiting); e != nil {
			t.Fatal(e)
		}
		if waiting {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("source authorization did not serialize")
}
