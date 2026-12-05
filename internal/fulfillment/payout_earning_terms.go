package fulfillment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"time"
)

func canonicalSourceFingerprint(raw []byte) (string, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return "", err
	}
	return digest(value), nil
}
func (s *PostgresService) freezeAcceptedRiderEarning(ctx context.Context, tx pgx.Tx, task DeliveryTask, now time.Time) error {
	// Canonical terms must use PostgreSQL's timestamp precision so the frozen
	// accepted_at remains equal to the owning task after process restart.
	now = now.UTC().Truncate(time.Microsecond)
	policy, err := loadFulfillmentPolicy(ctx, tx, task.tenantID, task.country)
	if err != nil {
		return err
	}
	if task.Earning.AmountMinor <= 0 || task.Earning.AmountMinor > financial.MaxSafeMinor || !fulfillmentIsUUID(task.AssignedRiderID) {
		return ErrInvalidRequest
	}
	snapshot, _ := json.Marshal(map[string]any{"source_kind": settlementsource.SourceRiderTask, "tenant_id": task.tenantID, "country": task.country, "task_id": task.ID, "reference_id": task.ID, "account_id": task.AssignedRiderID, "application_role": "RIDER", "assignment_revision": task.Revision, "earning_minor": task.Earning.AmountMinor, "currency": task.Earning.Currency, "commission_basis_points": policy.commissionBasisPoints, "tax_basis_points": policy.taxBasisPoints, "policy_version": policy.version, "settlement_cooling_seconds": int64(policy.settlementCooling / time.Second), "accepted_at": now})
	fingerprint, err := canonicalSourceFingerprint(snapshot)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.rider_earning_terms(tenant_id,country,task_id,rider_identity_id,assignment_revision,earning_minor,currency,commission_basis_points,tax_basis_points,policy_version,settlement_cooling_seconds,accepted_at,source_snapshot,source_fingerprint) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`, task.tenantID, task.country, task.ID, task.AssignedRiderID, task.Revision, task.Earning.AmountMinor, task.Earning.Currency, policy.commissionBasisPoints, policy.taxBasisPoints, policy.version, int64(policy.settlementCooling/time.Second), now, snapshot, fingerprint)
	return err
}
func (s *PostgresService) createAcceptedRiderEarning(ctx context.Context, tx pgx.Tx, task DeliveryTask, now time.Time) (bool, error) {
	var earning, commissionBPS, taxBPS, cooling int64
	var currency, version, fingerprint string
	var snapshot []byte
	err := tx.QueryRow(ctx, `SELECT earning_minor,currency,commission_basis_points,tax_basis_points,policy_version,settlement_cooling_seconds,source_snapshot,source_fingerprint FROM fulfillment.rider_earning_terms WHERE tenant_id=$1 AND country=$2 AND task_id=$3 AND rider_identity_id=$4 AND accepted_at=$5 ORDER BY assignment_revision DESC LIMIT 1`, task.tenantID, task.country, task.ID, task.AssignedRiderID, task.AcceptedAt).Scan(&earning, &currency, &commissionBPS, &taxBPS, &version, &cooling, &snapshot, &fingerprint)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	calculated, e := canonicalSourceFingerprint(snapshot)
	if e != nil || calculated != fingerprint || earning != task.Earning.AmountMinor || currency != task.Earning.Currency {
		return false, ErrPayoutAuthority
	}
	commission, ok := settlementBasisPoints(earning, commissionBPS)
	if !ok {
		return false, ErrInvalidRequest
	}
	tax, ok := settlementBasisPoints(commission, taxBPS)
	if !ok || tax > earning-commission {
		return false, ErrInvalidRequest
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.ledger_entries(id,tenant_id,country,account_identity_id,reference_id,kind,gross_minor,commission_minor,tax_minor,net_minor,currency,calculation_version,available_at,created_at,source_kind,source_snapshot,source_fingerprint) VALUES($1,$2,$3,$4,$5,'RIDER_DELIVERY_EARNING',$6,$7,$8,$9,$10,$11,$12,$13,'RIDER_TASK',$14,$15) ON CONFLICT(account_identity_id,reference_id,kind) DO NOTHING`, fulfillmentUUID("ledger", task.ID+":"+task.AssignedRiderID), task.tenantID, task.country, task.AssignedRiderID, task.ID, earning, commission, tax, earning-commission-tax, currency, "rider:"+version, now.Add(time.Duration(cooling)*time.Second), now, snapshot, fingerprint)
	return true, err
}
