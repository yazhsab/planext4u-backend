package settlementsource

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

// A customer's later refund does not undo the rider's accepted, delivered
// labor. Origin authority proves the original order and governed earning tariff;
// it is not the mutable customer payment eligibility used for vendor goods.
func validateRider(ctx context.Context, tx pgx.Tx, s Scope, e Entry) (any, error) {
	if e.Kind != "RIDER_DELIVERY_EARNING" {
		return nil, ErrIneligible
	}
	var v struct {
		SourceKind  string    `json:"source_kind"`
		TenantID    string    `json:"tenant_id"`
		Country     string    `json:"country"`
		TaskID      string    `json:"task_id"`
		ReferenceID string    `json:"reference_id"`
		AccountID   string    `json:"account_id"`
		Role        string    `json:"application_role"`
		Revision    int64     `json:"assignment_revision"`
		Earning     int64     `json:"earning_minor"`
		Currency    string    `json:"currency"`
		Commission  int64     `json:"commission_basis_points"`
		Tax         int64     `json:"tax_basis_points"`
		Policy      string    `json:"policy_version"`
		Cooling     int64     `json:"settlement_cooling_seconds"`
		AcceptedAt  time.Time `json:"accepted_at"`
	}
	if json.Unmarshal(e.SourceSnapshot, &v) != nil || v.SourceKind != SourceRiderTask || v.TenantID != s.TenantID || v.Country != s.Country || v.TaskID != e.ReferenceID || v.ReferenceID != e.ReferenceID || v.AccountID != s.AccountID || v.Role != "RIDER" || v.Revision < 1 || v.Earning != e.GrossMinor || v.Currency != e.Currency || v.Policy == "" || e.CalculationVersion != "rider:"+v.Policy || v.Cooling < 0 || v.Cooling > 2592000 {
		return nil, ErrIneligible
	}
	commission, err := financial.BasisPoints(v.Earning, v.Commission, false)
	if err != nil || commission != e.CommissionMinor {
		return nil, ErrIneligible
	}
	tax, err := financial.BasisPoints(commission, v.Tax, false)
	if err != nil || tax != e.TaxMinor {
		return nil, ErrIneligible
	}
	var originExists bool
	if err = tx.QueryRow(ctx, `SELECT to_regclass('fulfillment.settlement_task_origins') IS NOT NULL AND to_regclass('fulfillment.settlement_delivered_rider_sources') IS NOT NULL`).Scan(&originExists); err != nil {
		return nil, err
	}
	if !originExists {
		return nil, ErrIneligible
	}
	var stored []byte
	var accepted, delivered, created, available time.Time
	var orderID string
	err = tx.QueryRow(ctx, `SELECT a.source_snapshot,t.accepted_at,t.delivered_at,l.created_at,l.available_at,t.order_id::text FROM fulfillment.settlement_delivered_rider_sources t JOIN fulfillment.rider_earning_terms a ON a.task_id=t.id AND a.tenant_id=t.tenant_id AND a.country=t.country AND a.rider_identity_id=t.assigned_rider_identity_id AND a.accepted_at=t.accepted_at JOIN fulfillment.ledger_entries l ON l.id=$5 AND l.tenant_id=t.tenant_id AND l.country=t.country AND l.account_identity_id=t.assigned_rider_identity_id AND l.reference_id=t.id WHERE t.id=$1 AND t.tenant_id=$2 AND t.country=$3 AND t.assigned_rider_identity_id=$4 AND t.earning_minor=a.earning_minor AND t.currency=a.currency AND a.assignment_revision=$6 AND a.earning_minor=$7 AND a.currency=$8 AND a.commission_basis_points=$9 AND a.tax_basis_points=$10 AND a.policy_version=$11 AND a.settlement_cooling_seconds=$12 AND a.source_fingerprint=$13`, e.ReferenceID, s.TenantID, s.Country, s.AccountID, e.ID, v.Revision, v.Earning, v.Currency, v.Commission, v.Tax, v.Policy, v.Cooling, e.SourceFingerprint).Scan(&stored, &accepted, &delivered, &created, &available, &orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrIneligible
	}
	if err != nil {
		return nil, err
	}
	if !sameJSON(stored, e.SourceSnapshot) || !accepted.Equal(v.AcceptedAt) || delivered.Before(accepted) || created.Before(delivered) || !available.Equal(created.Add(time.Duration(v.Cooling)*time.Second)) {
		return nil, ErrIneligible
	}
	var authority []byte
	err = tx.QueryRow(ctx, `SELECT authority FROM fulfillment.settlement_task_origins WHERE tenant_id=$1 AND country=$2 AND task_id=$3 AND order_id=$4 AND earning_minor=$5 AND currency=$6`, s.TenantID, s.Country, e.ReferenceID, orderID, v.Earning, v.Currency).Scan(&authority)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrIneligible
	}
	if err != nil {
		return nil, err
	}
	if len(authority) < 3 || !json.Valid(authority) {
		return nil, ErrIneligible
	}
	return map[string]any{"accepted_earning": json.RawMessage(stored), "origin": json.RawMessage(authority), "delivered_at": delivered}, nil
}
