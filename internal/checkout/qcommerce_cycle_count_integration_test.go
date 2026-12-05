//go:build integration

package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
)

func TestPostgresQcommerceCycleCountsPreserveCustodyAndRefuseLedgerRepair(t *testing.T) {
	raw := os.Getenv("QCOMMERCE_CYCLE_COUNT_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("QCOMMERCE_CYCLE_COUNT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	owner, e := pgxpool.New(ctx, raw)
	if e != nil {
		t.Fatal(e)
	}
	defer owner.Close()
	all, e := migrations.Discover("../../migrations")
	if e != nil {
		t.Fatal(e)
	}
	conn, e := owner.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	e = runner.Up(ctx, all, "all")
	conn.Release()
	if e != nil {
		t.Fatal(e)
	}
	f := newPGPlaceFixture(t, owner)
	_, facility, _ := installQcommerceFixture(t, ctx, f)
	role := func(name string) *pgxpool.Pool {
		t.Helper()
		cfg, e := pgxpool.ParseConfig(raw)
		if e != nil {
			t.Fatal(e)
		}
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, e := c.Exec(ctx, "SET ROLE "+name); return e }
		p, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	admin, stockPool := role("planext4u_admin_runtime"), role("planext4u_inventory_runtime")
	ops, _ := qcommerce.NewService(admin, f.clock)
	stock, _ := inventory.NewPostgresService(stockPool, f.clock)
	variant := f.quote.Items[0].VariantID
	scope := inventory.Scope{TenantID: f.scope.TenantID, Country: "IN"}
	auth := qcommerce.Authorization{TenantID: scope.TenantID, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent review of segregated physical shelf count"}
	reserve := func(qty int) inventory.Reservation {
		t.Helper()
		r, _, e := stock.ReserveAtFacility(scope, "cycle-count-reserve-"+uuid.NewString(), "cycle-count-source-"+uuid.NewString(), facility, 1, []inventory.Line{{VariantID: variant, Quantity: qty}}, f.clock().Add(10*time.Minute))
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	current := func() qcommerce.Stock {
		t.Helper()
		p, e := ops.FacilityStock(ctx, scope.TenantID, "IN", facility, "", 100)
		if e != nil || len(p.Items) != 1 {
			t.Fatal("stock read", e)
		}
		return p.Items[0]
	}
	count := func(quantity int64) (qcommerce.CycleCountInput, qcommerce.Authorization) {
		t.Helper()
		s := current()
		f.advance(time.Second)
		in := qcommerce.CycleCountInput{Reference: "physical-count-" + uuid.NewString(), EvidenceReference: "reviewed-count-sheet-" + uuid.NewString(), ObservedAt: f.clock(), CountScope: qcommerce.UnallocatedShelf, ExpectedFacilityRevision: 1, Lines: []qcommerce.CycleCountLineInput{{VariantID: variant, ExpectedRevision: s.Revision, CountedAvailableQuantity: quantity}}}
		a := auth
		a.ChangeID = uuid.NewString()
		return in, a
	}
	apply := func(in qcommerce.CycleCountInput, a qcommerce.Authorization) error {
		b, _ := json.Marshal(in)
		return ops.Apply(ctx, a, qcommerce.ReconcileStock, facility, b)
	}
	held := reserve(2)
	in, a := count(6)
	if e = apply(in, a); e != nil {
		t.Fatal(e)
	}
	if s := current(); s.Available != 6 || !s.Reconciled {
		t.Fatal("loss count did not journal", s)
	}
	restarted, _ := qcommerce.NewService(admin, f.clock)
	ops = restarted
	if e = apply(in, a); e != nil {
		t.Fatal("count replay failed after restart", e)
	}
	changed := in
	changed.Lines = append([]qcommerce.CycleCountLineInput{}, in.Lines...)
	changed.Lines[0].CountedAvailableQuantity = 5
	if e = apply(changed, a); !errors.Is(e, qcommerce.ErrConflict) {
		t.Fatal("mutated count replay accepted", e)
	}
	committed := reserve(3)
	if _, e = stock.Commit(scope, committed.ID); e != nil {
		t.Fatal(e)
	}
	if s := current(); s.Available != 3 {
		t.Fatal(s)
	}
	in2, a2 := count(4)
	if e = apply(in2, a2); e != nil {
		t.Fatal(e)
	}
	// Neither RESERVED nor COMMITTED customer custody was rewritten by either
	// physical adjustment; normal releases/returns restore the originating pool.
	if r, e := stock.Get(scope, held.ID); e != nil || r.State != inventory.StateReserved || r.Lines[0].Quantity != 2 {
		t.Fatal("held custody changed", r, e)
	}
	if r, e := stock.Get(scope, committed.ID); e != nil || r.State != inventory.StateCommitted || r.Lines[0].Quantity != 3 {
		t.Fatal("committed custody changed", r, e)
	}
	if _, e = stock.Release(scope, held.ID); e != nil {
		t.Fatal(e)
	}
	if _, _, e = stock.Restock(scope, "cycle-count-actual-return", committed.ID, []inventory.Line{{VariantID: variant, Quantity: 3}}); e != nil {
		t.Fatal(e)
	}
	if s := current(); s.Available != 9 || !s.Reconciled {
		t.Fatal("custody returned to wrong stock after count", s)
	}
	var global int
	owner.QueryRow(ctx, `SELECT available_quantity FROM inventory.stock WHERE tenant_id=$1 AND country='IN' AND variant_id=$2`, scope.TenantID, variant).Scan(&global)
	if global != 10 {
		t.Fatal("count leaked into global vendor pool", global)
	}
	noChange, noAuth := count(9)
	if e = apply(noChange, noAuth); e != nil {
		t.Fatal(e)
	}
	// Both a no-difference observation and signed differences are independently
	// auditable; zero is a count receipt, never a fake zero ledger entry.
	page, e := ops.CycleCounts(ctx, scope.TenantID, "IN", facility, 0, 2)
	if e != nil || len(page.Items) != 2 || !page.HasMore || page.NextCursor == 0 {
		t.Fatal("bounded count history", page, e)
	}
	if line := page.Items[0].Lines[0]; line.Delta != 0 || line.JournalID != 0 || line.ResultRevision != line.ExpectedRevision+1 {
		t.Fatal("zero difference lost evidence/revision", line)
	}
	next, e := ops.CycleCounts(ctx, scope.TenantID, "IN", facility, page.NextCursor, 2)
	if e != nil || len(next.Items) != 1 || next.Items[0].Lines[0].Delta != -2 || next.Items[0].RequestedBy == next.Items[0].ApprovedBy {
		t.Fatal("signed maker/checker receipt missing", next, e)
	}
	if p, e := ops.CycleCounts(ctx, uuid.NewString(), "IN", facility, 0, 100); e != nil || len(p.Items) != 0 {
		t.Fatal("cross tenant count leaked", e)
	}
	if p, e := ops.CycleCounts(ctx, scope.TenantID, "NG", facility, 0, 100); e != nil || len(p.Items) != 0 {
		t.Fatal("cross country count leaked", e)
	}
	// A count taken from an obsolete snapshot must not consume a later hold.
	stale, staleAuth := count(9)
	concurrentHold := reserve(1)
	if e = apply(stale, staleAuth); !errors.Is(e, qcommerce.ErrConflict) {
		t.Fatal("stale count overwrote a new reservation", e)
	}
	if _, e = stock.Release(scope, concurrentHold.ID); e != nil {
		t.Fatal(e)
	}
	bad, badAuth := count(9)
	bad.CountScope = "TOTAL_INCLUDING_RESERVED"
	if e = apply(bad, badAuth); !errors.Is(e, qcommerce.ErrInvalid) {
		t.Fatal("ambiguous physical count scope accepted", e)
	}
	bad, badAuth = count(9)
	badAuth.ApprovedBy = badAuth.RequestedBy
	if e = apply(bad, badAuth); !errors.Is(e, qcommerce.ErrForbidden) {
		t.Fatal("self approved count accepted", e)
	}
	bad, badAuth = count(9)
	bad.ObservedAt = f.clock().Add(time.Second)
	if e = apply(bad, badAuth); !errors.Is(e, qcommerce.ErrInvalid) {
		t.Fatal("future observation accepted", e)
	}
	bad, badAuth = count(9)
	bad.ExpectedFacilityRevision = 99
	if e = apply(bad, badAuth); !errors.Is(e, qcommerce.ErrConflict) {
		t.Fatal("stale facility count accepted", e)
	}
	duplicate, duplicateAuth := count(9)
	duplicate.Reference = in.Reference
	if e = apply(duplicate, duplicateAuth); !errors.Is(e, qcommerce.ErrConflict) {
		t.Fatal("same physical sheet counted twice", e)
	}
	// An operator cannot repair a corrupt book balance by presenting a count.
	owner.Exec(ctx, `UPDATE inventory.facility_stock SET available_quantity=available_quantity+1 WHERE tenant_id=$1 AND country='IN' AND facility_id=$2 AND variant_id=$3`, scope.TenantID, facility, variant)
	corrupt, corruptAuth := count(10)
	if e = apply(corrupt, corruptAuth); !errors.Is(e, qcommerce.ErrConflict) {
		t.Fatal("cycle count silently repaired corrupt ledger", e)
	}
	owner.Exec(ctx, `UPDATE inventory.facility_stock SET available_quantity=available_quantity-1 WHERE tenant_id=$1 AND country='IN' AND facility_id=$2 AND variant_id=$3`, scope.TenantID, facility, variant)
	// Two approvals from the same stock revision cannot both replace reality.
	first, firstAuth := count(8)
	second, secondAuth := first, firstAuth
	second.Reference = "concurrent-count-" + uuid.NewString()
	secondAuth.ChangeID = uuid.NewString()
	second.Lines = append([]qcommerce.CycleCountLineInput{}, first.Lines...)
	second.Lines[0].CountedAvailableQuantity = 7
	var wg sync.WaitGroup
	out := make(chan error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); out <- apply(first, firstAuth) }()
	go func() { defer wg.Done(); out <- apply(second, secondAuth) }()
	wg.Wait()
	close(out)
	success, conflicts := 0, 0
	for e := range out {
		if e == nil {
			success++
		} else if errors.Is(e, qcommerce.ErrConflict) {
			conflicts++
		} else {
			t.Fatal(e)
		}
	}
	if success != 1 || conflicts != 1 || !current().Reconciled {
		t.Fatal("concurrent count did not serialize", success, conflicts)
	}
	// Audit evidence is append-only to the real administrator role.
	if _, e = admin.Exec(ctx, `UPDATE inventory.facility_cycle_count_lines SET counted_quantity=counted_quantity+1 WHERE change_id=$1`, a.ChangeID); e == nil {
		t.Fatal("runtime rewrote count evidence")
	}
	down, e := os.ReadFile("../../migrations/inventory/000005_facility_cycle_counts.down.sql")
	if e != nil {
		t.Fatal(e)
	}
	tx, e := owner.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	_, e = tx.Exec(ctx, string(down))
	tx.Rollback(ctx)
	if e == nil {
		t.Fatal("rollback erased audited count")
	}
}
