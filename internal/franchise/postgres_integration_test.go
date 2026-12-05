//go:build integration

package franchise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPostgresFranchiseProfitAuthorityReplayHierarchyReversalAndIsolation(t *testing.T) {
	url := os.Getenv("FRANCHISE_DATABASE_TEST_URL")
	if url == "" {
		t.Skip("FRANCHISE_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	if err = runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, "SET ROLE planext4u_admin_runtime")
		return e
	}
	restricted, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer restricted.Close()
	now := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	service, _ := NewService(restricted, func() time.Time { return now })
	if err = service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	a := Authorization{TenantID: uuid.NewString(), Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verified finance acceptance fixture"}
	apply := func(action, target string, payload any) Authorization {
		t.Helper()
		v := a
		v.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(payload)
		if e := service.Apply(ctx, v, action, target, raw); e != nil {
			t.Fatalf("%s: %v", action, e)
		}
		return v
	}
	apply(PublishRules, financial.Version, map[string]string{"version": financial.Version})
	master, mini, micro := uuid.NewString(), uuid.NewString(), uuid.NewString()
	codes := []string{"600001", "600002", "600003", "600004", "600005"}
	initialCodes := append([]string{}, codes...)
	for i := 1; i < 10; i++ {
		for j := 0; j < 4; j++ {
			codes = append(codes, fmt.Sprintf("600%03d", 10+i*4+j))
		}
	}
	apply(CreateCenter, master, Center{ID: master, Tier: "MASTER", Name: "Chennai master", PostalCodes: codes})
	apply(CreateCenter, mini, Center{ID: mini, Tier: "MINI", ParentID: master, Name: "Chennai mini", PostalCodes: initialCodes})
	apply(CreateCenter, micro, Center{ID: micro, Tier: "MICRO", ParentID: mini, Name: "Chennai micro", PostalCodes: []string{"600001", "600005"}})
	for _, code := range codes[1:4] {
		id := uuid.NewString()
		apply(CreateCenter, id, Center{ID: id, Tier: "MICRO", ParentID: mini, Name: "Neighbourhood micro", PostalCodes: []string{code}})
	}
	fifth := uuid.NewString()
	raw, _ := json.Marshal(Center{ID: fifth, Tier: "MICRO", ParentID: mini, Name: "Fifth micro", PostalCodes: []string{"600005"}})
	bad := a
	bad.ChangeID = uuid.NewString()
	if err = service.Apply(ctx, bad, CreateCenter, fifth, raw); !errors.Is(err, ErrConflict) {
		t.Fatalf("fifth child accepted: %v", err)
	}
	for i := 0; i < 4; i++ {
		id := uuid.NewString()
		holder := uuid.NewString()
		if _, e := pool.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, holder, a.TenantID, now); e != nil {
			t.Fatal(e)
		}
		apply(GrantLicense, id, License{ID: id, CenterID: master, HolderID: holder, ValidFrom: now.AddDate(0, -1, 0), VerificationReference: "verified-license-evidence"})
	}
	// Non-active historical license must never receive a share.
	_, err = pool.Exec(ctx, `INSERT INTO fulfillment.franchise_licenses VALUES($1,$2,'IN',$3,$4,$5,$6,'historical-license',$7,$5)`, uuid.NewString(), a.TenantID, master, uuid.NewString(), now.AddDate(0, -2, 0), now.AddDate(0, -1, 0), a.ApprovedBy)
	if err != nil {
		t.Fatal(err)
	}
	paymentID, orderID, customerID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	completed := now.Add(-48 * time.Hour)
	_, err = pool.Exec(ctx, `INSERT INTO payment.payments(id,tenant_id,country,customer_identity_id,order_reference,method,status,amount_minor,currency,idempotency_key,request_fingerprint,created_at,updated_at) VALUES($1,$2,'IN',$3,'profit-source','RAZORPAY','CAPTURED',20000000,'INR','profit-source-command',$4,$5,$5)`, paymentID, a.TenantID, customerID, strings.Repeat("a", 64), completed)
	if err != nil {
		t.Fatal(err)
	}
	snap := order.CheckoutSnapshot{CheckoutReference: "profit-source", PaymentID: paymentID, PaymentMethod: "RAZORPAY", Total: order.Money{AmountMinor: 20000000, Currency: "INR"}, Address: order.AddressSnapshot{PostalCode: "600001"}}
	encoded, _ := json.Marshal(snap)
	_, err = pool.Exec(ctx, `INSERT INTO ordering.orders(id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,allowed_actions,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'COMPLETED',$4,'{}',$5,$5)`, orderID, a.TenantID, customerID, encoded, completed)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO ordering.timeline_events(order_id,status,actor,created_at) VALUES($1,'COMPLETED','CUSTOMER',$2)`, orderID, completed)
	if err != nil {
		t.Fatal(err)
	}
	record := ProfitRecord{OrderID: orderID, MicroCenterID: micro, Costs: Costs{COGSMinor: 10000000}, EvidenceReference: "cost-ledger-verified-001"}
	costChange := apply(RecordProfit, orderID, record)
	recordRaw, _ := json.Marshal(record)
	if err = service.Apply(ctx, costChange, RecordProfit, orderID, recordRaw); err != nil {
		t.Fatal("replay cost", err)
	}
	record.Costs.COGSMinor++
	changed, _ := json.Marshal(record)
	if err = service.Apply(ctx, costChange, RecordProfit, orderID, changed); !errors.Is(err, ErrConflict) {
		t.Fatal("changed replay", err)
	}
	// A correction is revisioned, keeps its prior evidence, and is replay-safe.
	record.Costs.COGSMinor--
	record.EvidenceReference = "corrected-cost-evidence-002"
	amendment := CostAmendment{ProfitRecord: record, ExpectedRevision: 1}
	amendAuth := apply(AmendProfit, orderID, amendment)
	amendRaw, _ := json.Marshal(amendment)
	if err = service.Apply(ctx, amendAuth, AmendProfit, orderID, amendRaw); err != nil {
		t.Fatal("correction replay", err)
	}
	staleAmend := a
	staleAmend.ChangeID = uuid.NewString()
	if err = service.Apply(ctx, staleAmend, AmendProfit, orderID, amendRaw); !errors.Is(err, ErrConflict) {
		t.Fatal("stale cost correction", err)
	}
	var historicalEvidence string
	if err = pool.QueryRow(ctx, `SELECT evidence_reference FROM fulfillment.franchise_cost_history WHERE tenant_id=$1 AND order_id=$2 AND revision=1`, a.TenantID, orderID).Scan(&historicalEvidence); err != nil || historicalEvidence != "cost-ledger-verified-001" {
		t.Fatalf("lost accounting history: %s %v", historicalEvidence, err)
	}
	period := Period{StartsAt: now.Add(-72 * time.Hour), EndsAt: now.Add(-24 * time.Hour), PolicyVersion: financial.Version}
	partial := a
	partial.ChangeID = uuid.NewString()
	periodRaw, _ := json.Marshal(period)
	if err = service.Apply(ctx, partial, PostDistribution, uuid.NewString(), periodRaw); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("incomplete 4/10 network accepted: %v", err)
	}
	for i := 1; i < 10; i++ {
		parent := uuid.NewString()
		codes := []string{}
		for j := 0; j < 4; j++ {
			codes = append(codes, fmt.Sprintf("600%03d", 10+i*4+j))
		}
		apply(CreateCenter, parent, Center{ID: parent, Tier: "MINI", ParentID: master, Name: "Additional mini", PostalCodes: codes})
		for _, code := range codes {
			id := uuid.NewString()
			apply(CreateCenter, id, Center{ID: id, Tier: "MICRO", ParentID: parent, Name: "Additional micro", PostalCodes: []string{code}})
		}
	}
	radiusChange := apply(UpdateRadius, micro, map[string]any{"center_id": micro, "expected_revision": 1, "radius_meters": 6000})
	radiusRaw, _ := json.Marshal(map[string]any{"center_id": micro, "expected_revision": 1, "radius_meters": 6000})
	if err = service.Apply(ctx, radiusChange, UpdateRadius, micro, radiusRaw); err != nil {
		t.Fatal("radius replay", err)
	}
	staleRadius := a
	staleRadius.ChangeID = uuid.NewString()
	if err = service.Apply(ctx, staleRadius, UpdateRadius, micro, radiusRaw); !errors.Is(err, ErrConflict) {
		t.Fatal("stale radius update", err)
	}
	id := uuid.NewString()
	auth := a
	auth.ChangeID = uuid.NewString()
	raw, _ = json.Marshal(period)
	var wg sync.WaitGroup
	failures := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); failures <- service.Apply(ctx, auth, PostDistribution, id, raw) }()
	}
	wg.Wait()
	close(failures)
	for e := range failures {
		if e != nil {
			t.Fatal("concurrent restart replay", e)
		}
	}
	service, _ = NewService(restricted, func() time.Time { return now })
	w, err := service.Workspace(ctx, a.TenantID, "IN")
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Statements) != 1 || len(w.Entries) != 4 {
		t.Fatalf("duplicate distribution: %+v", w)
	}
	st := w.Statements[0]
	if st.NetProfitMinor != 10000000 || st.PlatformRetainedMinor != 7600000 || len(st.Pools) != 3 {
		t.Fatalf("financial statement %+v", st)
	}
	for _, entry := range w.Entries {
		if entry.AmountMinor != 175000 || entry.CenterID != master {
			t.Fatalf("four verified holders: %+v", entry)
		}
	}
	wrong := auth
	amendment.ExpectedRevision = 2
	amendRaw, _ = json.Marshal(amendment)
	staleAmend.ChangeID = uuid.NewString()
	if e := service.Apply(ctx, staleAmend, AmendProfit, orderID, amendRaw); !errors.Is(e, ErrConflict) {
		t.Fatal("closed statement costs mutated", e)
	}
	if len(w.Costs) != 1 || w.Costs[0].Revision != 2 || len(w.Licenses) != 5 {
		t.Fatalf("workspace inputs missing: costs %d licences %d", len(w.Costs), len(w.Licenses))
	}
	wrong.Country = "NG"
	if e := service.Apply(ctx, wrong, PostDistribution, id, raw); !errors.Is(e, ErrConflict) {
		t.Fatalf("cross-country replay: %v", e)
	}
	wrong = auth
	wrong.ApprovedBy = wrong.RequestedBy
	if e := service.Apply(ctx, wrong, PostDistribution, id, raw); !errors.Is(e, ErrForbidden) {
		t.Fatalf("self approval: %v", e)
	}
	wrong = auth
	wrong.ChangeID = uuid.NewString()
	if e := service.Apply(ctx, wrong, PostDistribution, uuid.NewString(), raw); !errors.Is(e, ErrConflict) {
		t.Fatalf("overlap: %v", e)
	}
	other, err := service.Workspace(ctx, uuid.NewString(), "IN")
	if err != nil || len(other.Statements) != 0 || len(other.Entries) != 0 {
		t.Fatal("tenant leakage")
	}
	reverse := apply(ReverseDistribution, id, map[string]string{"batch_id": id})
	reverseRaw, _ := json.Marshal(map[string]string{"batch_id": id})
	if e := service.Apply(ctx, reverse, ReverseDistribution, id, reverseRaw); e != nil {
		t.Fatal(e)
	}
	w, err = service.Workspace(ctx, a.TenantID, "IN")
	if err != nil || w.Statements[0].State != "REVERSED" || len(w.Entries) != 8 {
		t.Fatalf("reverse: %+v %v", w, err)
	}
	var total int64
	for _, entry := range w.Entries {
		total += entry.AmountMinor
	}
	if total != 0 {
		t.Fatalf("reverse leaked money %d", total)
	}
	record.EvidenceReference = "reconciled-cost-evidence-003"
	apply(AmendProfit, orderID, CostAmendment{ProfitRecord: record, ExpectedRevision: 2})
	apply(PostDistribution, uuid.NewString(), period)
	// Current source cash authority is checked on every new close, not taken from
	// an old cost receipt. A refund pending elsewhere cannot fund franchise pools.
	_, err = pool.Exec(ctx, `UPDATE payment.payments SET status='REFUND_REQUESTED' WHERE id=$1`, paymentID)
	if err != nil {
		t.Fatal(err)
	}
	w, err = service.Workspace(ctx, a.TenantID, "IN")
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range w.Statements {
		if statement.State == "POSTED" {
			if !statement.RequiresReconciliation {
				t.Fatal("late refund not flagged for financial review")
			}
			apply(ReverseDistribution, statement.ID, map[string]string{"batch_id": statement.ID})
		}
	}
	wrong = a
	wrong.ChangeID = uuid.NewString()
	if e := service.Apply(ctx, wrong, PostDistribution, uuid.NewString(), raw); !errors.Is(e, ErrIncomplete) {
		t.Fatalf("unsettled source cash: %v", e)
	}
	for _, migration := range all {
		if migration.Service != "fulfillment" || (migration.Version != 12 && migration.Version != 13 && migration.Version != 14) {
			continue
		}
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		var sourceUpgrade *migrations.Migration
		if migration.Version == 13 {
			for i := range all {
				if all[i].Service == "fulfillment" && all[i].Version == 14 {
					sourceUpgrade = &all[i]
					break
				}
			}
			if sourceUpgrade != nil {
				_, e = tx.Exec(ctx, sourceUpgrade.Down)
			}
		}
		if e == nil {
			_, e = tx.Exec(ctx, migration.Down)
		}
		if e == nil {
			_, e = tx.Exec(ctx, migration.Up)
		}
		if e == nil && sourceUpgrade != nil {
			_, e = tx.Exec(ctx, sourceUpgrade.Up)
		}
		_ = tx.Rollback(ctx)
		if e != nil {
			t.Fatalf("franchise rollback/upgrade %d: %v", migration.Version, e)
		}
	}
}
