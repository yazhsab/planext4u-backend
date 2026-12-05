package franchisepayout

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
)

type batchCheck struct{ eligible bool }

func add(a, b int64) (int64, error) {
	if b > 0 && a > math.MaxInt64-b || b < 0 && a < math.MinInt64-b {
		return 0, ErrInvalid
	}
	v := a + b
	if v > financial.MaxSafeMinor || v < -financial.MaxSafeMinor {
		return 0, ErrInvalid
	}
	return v, nil
}

// Every cash commitment is deducted, including ambiguous transfers. The live
// source authority is checked again; an accrual is not irrevocable bank funding.
func accountFor(ctx context.Context, tx pgx.Tx, tenant, country, holder, currency string, now time.Time, memo map[string]batchCheck) (Account, error) {
	a := Account{HolderID: holder, Currency: currency}
	if memo == nil {
		memo = map[string]batchCheck{}
	}
	rows, err := tx.Query(ctx, `SELECT batch_id::text,sum(amount_minor)::bigint FROM fulfillment.franchise_profit_entries WHERE tenant_id=$1 AND country=$2 AND holder_id=$3 AND currency=$4 GROUP BY batch_id ORDER BY batch_id LIMIT 1001`, tenant, country, holder, currency)
	if err != nil {
		return a, err
	}
	type contribution struct {
		id     string
		amount int64
	}
	groups := []contribution{}
	for rows.Next() {
		var c contribution
		if err = rows.Scan(&c.id, &c.amount); err != nil {
			rows.Close()
			return a, err
		}
		groups = append(groups, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return a, err
	}
	if len(groups) > 1000 {
		return a, ErrInvalid
	}
	var eligible int64
	unchecked := []string{}
	for _, g := range groups {
		if _, ok := memo[g.id]; g.amount > 0 && !ok {
			unchecked = append(unchecked, g.id)
		}
	}
	if len(unchecked) > 0 {
		eligibility, e := franchise.PayableBatchEligibility(ctx, tx, tenant, country, unchecked)
		if e != nil {
			return a, e
		}
		for _, id := range unchecked {
			memo[id] = batchCheck{eligible: eligibility[id]}
		}
	}
	for _, g := range groups {
		a.EarnedMinor, err = add(a.EarnedMinor, g.amount)
		if err != nil {
			return a, err
		}
		if g.amount <= 0 {
			continue
		}
		check := memo[g.id]
		if !check.eligible {
			a.RequiresReconciliation = true
			continue
		}
		eligible, err = add(eligible, g.amount)
		if err != nil {
			return a, err
		}
	}
	var anomaly bool
	err = tx.QueryRow(ctx, `SELECT COALESCE(sum(verified_paid_minor),0)::bigint,
 COALESCE(sum(amount_minor) FILTER(WHERE verified_paid_minor=0 AND status NOT IN('PAID','FAILED','CANCELLED')),0)::bigint,
 COALESCE(bool_or(requires_reconciliation),false)
 FROM fulfillment.franchise_payouts WHERE tenant_id=$1 AND country=$2 AND holder_id=$3 AND currency=$4`, tenant, country, holder, currency).Scan(&a.PaidMinor, &a.ReservedMinor, &anomaly)
	if err != nil {
		return a, err
	}
	a.RequiresReconciliation = a.RequiresReconciliation || anomaly
	committed, err := financial.Add(a.PaidMinor, a.ReservedMinor)
	if err != nil || committed > financial.MaxSafeMinor {
		return a, ErrInvalid
	}
	if a.PaidMinor > a.EarnedMinor {
		a.DebtMinor, err = add(a.PaidMinor, -a.EarnedMinor)
		if err != nil {
			return a, err
		}
		a.RequiresReconciliation = true
	}
	if committed > eligible {
		a.RequiresReconciliation = true
	}
	if !a.RequiresReconciliation && eligible > committed {
		a.AvailableMinor = eligible - committed
	}
	err = tx.QueryRow(ctx, `SELECT d.reference,d.expected_name FROM bankverification.franchise_destinations d
 WHERE d.tenant_id=$1 AND d.country=$2 AND d.subject_id=$3
 AND EXISTS(SELECT 1 FROM identity.franchise_license_holders i WHERE i.id=d.subject_id::text AND i.tenant_id=d.tenant_id::text)
 AND identity.participant_is_operational(d.tenant_id::text,d.country::text,d.subject_id::text)
 AND EXISTS(SELECT 1 FROM fulfillment.franchise_licenses l WHERE l.tenant_id=d.tenant_id AND l.country=d.country AND l.holder_id=d.subject_id AND l.valid_from<=$4 AND (l.valid_until IS NULL OR l.valid_until>$4))
 ORDER BY d.updated_at DESC,d.id DESC LIMIT 1`, tenant, country, holder, now).Scan(&a.BankReference, &a.HolderName)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	a.BankReady = bankReference(a.BankReference)
	return a, nil
}

func (s *Service) Workspace(ctx context.Context, tenant, country string) (Workspace, error) {
	w := Workspace{ProviderConfigured: s.provider != nil, Accounts: []Account{}, Payouts: []Payout{}}
	if !validScope(tenant, country) {
		return w, ErrForbidden
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return w, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT holder_id::text,currency FROM fulfillment.franchise_profit_entries WHERE tenant_id=$1 AND country=$2
 UNION SELECT holder_id::text,currency FROM fulfillment.franchise_payouts WHERE tenant_id=$1 AND country=$2 ORDER BY 1,2 LIMIT 1001`, tenant, country)
	if err != nil {
		return w, err
	}
	type key struct{ holder, currency string }
	keys := []key{}
	for rows.Next() {
		var k key
		if err = rows.Scan(&k.holder, &k.currency); err != nil {
			rows.Close()
			return w, err
		}
		keys = append(keys, k)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return w, err
	}
	if len(keys) > 1000 {
		return w, ErrInvalid
	}
	memo := map[string]batchCheck{}
	accounts := map[key]Account{}
	for _, k := range keys {
		a, e := accountFor(ctx, tx, tenant, country, k.holder, k.currency, s.clock().UTC(), memo)
		if e != nil {
			return w, e
		}
		w.Accounts = append(w.Accounts, a)
		accounts[k] = a
	}
	rows, err = tx.Query(ctx, publicSelect+` WHERE tenant_id=$1 AND country=$2 ORDER BY created_at DESC,id LIMIT 100`, tenant, country)
	if err != nil {
		return w, err
	}
	for rows.Next() {
		var p Payout
		if err = scanPublic(rows, &p); err != nil {
			rows.Close()
			return w, err
		}
		p.RequiresReconciliation = p.RequiresReconciliation || accounts[key{p.HolderID, p.Currency}].RequiresReconciliation || p.Status == Review || p.Status == Unknown
		w.Payouts = append(w.Payouts, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return w, err
	}
	return w, tx.Commit(ctx)
}

const publicSelect = `SELECT id::text,revision,holder_id::text,bank_reference,amount_minor,currency,status,COALESCE(provider_reference,''),COALESCE(settlement_reference,''),attempt_count,created_at,updated_at,requires_reconciliation,
 (dispatch_started_at IS NULL AND status IN('QUEUED','REQUIRES_REVIEW')),
 (status='REQUIRES_REVIEW' OR requires_reconciliation OR (dispatch_started_at IS NOT NULL AND status IN('PAID','FAILED'))) FROM fulfillment.franchise_payouts`

func scanPublic(row pgx.Row, p *Payout) error {
	return row.Scan(&p.ID, &p.Revision, &p.HolderID, &p.BankReference, &p.AmountMinor, &p.Currency, &p.Status, &p.ProviderReference, &p.SettlementReference, &p.AttemptCount, &p.CreatedAt, &p.UpdatedAt, &p.RequiresReconciliation, &p.CanCancel, &p.CanRetry)
}
