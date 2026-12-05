//go:build integration

package checkout

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type geoTransactionProbe struct {
	calls     int
	deny      bool
	scope     commercialgeo.Scope
	decisions []commercialgeo.Decision
}

func (p *geoTransactionProbe) Resolve(context.Context, commercialgeo.Scope, string, string, string, string) (commercialgeo.Decision, error) {
	return commercialgeo.Decision{}, commercialgeo.ErrIncomplete
}
func (p *geoTransactionProbe) ValidateInTransaction(ctx context.Context, tx pgx.Tx, s commercialgeo.Scope, d []commercialgeo.Decision) error {
	p.calls++
	p.scope = s
	p.decisions = cloneGeo(d)
	var isolation string
	if err := tx.QueryRow(ctx, `SHOW transaction_isolation`).Scan(&isolation); err != nil {
		return err
	}
	if isolation != "read committed" {
		return commercialgeo.ErrInvalid
	}
	if p.deny {
		return commercialgeo.ErrIncomplete
	}
	return nil
}

func TestPostgresPlaceGeographyBindsPRDVendorsAndAuthorizesAtomically(t *testing.T) {
	dsn := os.Getenv("CHECKOUT_INTENT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CHECKOUT_INTENT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	all, err := migrations.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	if err = runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	f := newPGPlaceFixture(t, pool)
	q := cloneQuote(f.quote)
	q.CommercialPolicyVersion = financial.Version
	for i := range q.LineCommercialTerms {
		q.LineCommercialTerms[i].VendorTier = "LOCAL_BASIC"
	}
	seen := map[string]bool{}
	for _, line := range q.LineCommercialTerms {
		if !seen[line.VendorID] {
			q.GeographyDecisions = append(q.GeographyDecisions, geoDecision(f.scope, line.VendorID, q.Address.ID, line.VendorTier))
			seen[line.VendorID] = true
		}
	}
	intent := placeIntent{ID: uuid.NewString(), Key: f.key, Fingerprint: q.ID + "\x00COD", Scope: f.scope, Quote: q, Method: "COD", Reference: "geo-authorized-purchase", ReservationExpiresAt: f.clock().Add(time.Hour)}
	probe := &geoTransactionProbe{deny: true}
	f.store.SetCommercialGeographyValidator(probe)
	if _, _, err = f.store.createPlaceIntent(ctx, intent); !errors.Is(err, ErrCommercialTerms) {
		t.Fatal("revoked decision accepted", err)
	}
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM commerce.checkout_place_intents WHERE tenant_id=$1`, f.scope.TenantID).Scan(&count); err != nil || count != 0 {
		t.Fatal("failed validation persisted financial authorization", count, err)
	}
	if probe.calls != 1 || probe.scope != geoScope(f.scope) || len(probe.decisions) != len(q.GeographyDecisions) {
		t.Fatal("authority not bound to exact scope/decisions")
	}
	changed := intent
	changed.Quote = cloneQuote(q)
	changed.Quote.GeographyDecisions = nil
	if _, _, err = f.store.createPlaceIntent(ctx, changed); !errors.Is(err, ErrCommercialTerms) || probe.calls != 1 {
		t.Fatal("missing decision bypassed caller binding", err)
	}
	probe.deny = false
	saved, replay, err := f.store.createPlaceIntent(ctx, intent)
	if err != nil || replay || !validQuoteGeography(f.scope, saved.Quote) {
		t.Fatal("valid authorization did not persist purchased evidence", err)
	}
	probe.deny = true
	if _, replay, err = f.store.createPlaceIntent(ctx, intent); err != nil || !replay || probe.calls != 2 {
		t.Fatal("accepted intent changed after later revocation", err)
	}
	intent.ID = uuid.NewString()
	intent.Key += "-new-authorization"
	if _, _, err = f.store.createPlaceIntent(ctx, intent); !errors.Is(err, ErrCommercialTerms) {
		t.Fatal("new purchase used revoked evidence", err)
	}
	// This probe deliberately authorizes no domain effects. Remove its due
	// work from the shared fixture queue before another integration case runs.
	if _, err = pool.Exec(ctx, `UPDATE commerce.checkout_place_intents SET state='CANCELLED',next_attempt_at=NULL WHERE tenant_id=$1`, f.scope.TenantID); err != nil {
		t.Fatal(err)
	}
}
