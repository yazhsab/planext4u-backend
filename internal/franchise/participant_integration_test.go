//go:build integration

package franchise

import (
	"encoding/json"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/participants"
	"testing"
	"time"
)

func TestPostgresParticipantRejectionStopsFutureCommissionWithoutErasingEarnedPeriod(t *testing.T) {
	f := newRevenueFixture(t)
	f.network()
	var holder string
	if err := f.pool.QueryRow(f.ctx, `SELECT holder_id::text FROM fulfillment.franchise_licenses WHERE tenant_id=$1 AND country='IN'`, f.a.TenantID).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	at := f.now.Add(-96 * time.Hour)
	lifecycle, _ := participants.NewService(f.restricted, func() time.Time { return at })
	mutate := func(action string, payload any) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		a := participants.Authorization{TenantID: f.a.TenantID, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: f.a.RequestedBy, ApprovedBy: f.a.ApprovedBy, Reason: "Independent lifecycle document verification"}
		if err := lifecycle.Apply(f.ctx, a, action, holder, raw); err != nil {
			t.Fatal(err)
		}
	}
	mutate(participants.Register, participants.Input{IdentityID: holder, Roles: []string{participants.Roles[0]}, PrimaryRole: participants.Roles[0]})
	at = f.now.Add(-80 * time.Hour)
	mutate(participants.SetStatus, participants.StatusInput{IdentityID: holder, ExpectedRevision: 1, Status: participants.Online, VerificationReference: "independent-verified-holder"})
	source := func() {
		t.Helper()
		id, payment := uuid.NewString(), uuid.NewString()
		f.payment(payment, "catalog-revenue-source", "RAZORPAY", 15000)
		f.catalog(id, payment, 15000, 0)
		f.apply(RecordProfit, id, ProfitRecord{SourceKind: SourceCatalog, SourceID: id, MicroCenterID: f.micro, Costs: Costs{COGSMinor: 5000}, EvidenceReference: "approved-operational-costs"})
	}
	source()
	at = f.now.Add(-24 * time.Hour)
	mutate(participants.SetStatus, participants.StatusInput{IdentityID: holder, ExpectedRevision: 2, Status: participants.Rejected})
	first := uuid.NewString()
	f.apply(PostDistribution, first, Period{StartsAt: f.now.Add(-72 * time.Hour), EndsAt: at, PolicyVersion: financial.Version})
	var earned int64
	if err := f.pool.QueryRow(f.ctx, `SELECT COALESCE(sum(amount_minor),0) FROM fulfillment.franchise_profit_entries WHERE tenant_id=$1 AND country='IN' AND holder_id=$2`, f.a.TenantID, holder).Scan(&earned); err != nil || earned != 700 {
		t.Fatal("rejection retrospectively erased earned commission", earned, err)
	}
	// Same licensed identity now receives no share for a later completed order.
	f.completed = f.now.Add(-12 * time.Hour)
	source()
	second := uuid.NewString()
	f.apply(PostDistribution, second, Period{StartsAt: at, EndsAt: f.now, PolicyVersion: financial.Version})
	if err := f.pool.QueryRow(f.ctx, `SELECT COALESCE(sum(amount_minor),0) FROM fulfillment.franchise_profit_entries WHERE tenant_id=$1 AND country='IN' AND holder_id=$2`, f.a.TenantID, holder).Scan(&earned); err != nil || earned != 700 {
		t.Fatal("rejected holder received a future share or old cash vanished", earned, err)
	}
	var unallocated int64
	if err := f.pool.QueryRow(f.ctx, `SELECT COALESCE(sum((pool->'pool'->>'unallocated_minor')::bigint),0) FROM fulfillment.franchise_batches b CROSS JOIN LATERAL jsonb_array_elements(b.snapshot->'pools') pool WHERE b.id=$1`, second).Scan(&unallocated); err != nil || unallocated != 2400 {
		t.Fatal("unallocated liability disappeared", unallocated, err)
	}
}
