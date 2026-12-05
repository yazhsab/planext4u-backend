package fulfillment

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
)

// SeedSupplierSettlement accepts source identity only. The original purchased
// agreement and actual completed, funded source determine every monetary field.
// A false payable with no error means the original agreement owes zero cash.
func (s *PostgresService) SeedSupplierSettlement(ctx context.Context, actor Actor, account, kind, reference string) (LedgerEntry, bool, error) {
	if !postgresFulfillmentActor(actor) || !hasAnyRole(actor, "SETTLEMENT_WORKER", "FINANCE", "SUPER_ADMIN") || !fulfillmentIsUUID(account) || !fulfillmentIsUUID(reference) {
		return LedgerEntry{}, false, ErrForbidden
	}
	_, _, validator := s.payoutConfiguration.current()
	if validator == nil {
		return LedgerEntry{}, false, ErrPayoutAuthority
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return LedgerEntry{}, false, err
	}
	defer tx.Rollback(ctx)
	entry, payable, err := s.seedSupplierInTransaction(ctx, tx, settlementsource.Scope{TenantID: actor.TenantID, Country: actor.Country, AccountID: account, ApplicationRole: "VENDOR"}, kind, reference)
	if err != nil {
		return LedgerEntry{}, false, err
	}
	return entry, payable, tx.Commit(ctx)
}

func (s *PostgresService) seedSupplierInTransaction(ctx context.Context, tx pgx.Tx, scope settlementsource.Scope, kind, reference string) (LedgerEntry, bool, error) {
	if err := payoutLock(ctx, tx, scope.TenantID, scope.Country, scope.AccountID); err != nil {
		return LedgerEntry{}, false, err
	}
	original, err := settlementsource.LoadSupplierPayable(ctx, tx, scope, kind, reference)
	if err != nil {
		return LedgerEntry{}, false, err
	}
	if original.NetMinor == 0 {
		return LedgerEntry{}, false, nil
	}
	policy, err := loadFulfillmentPolicy(ctx, tx, scope.TenantID, scope.Country)
	if err != nil {
		return LedgerEntry{}, false, err
	}
	now := s.Now()
	id := fulfillmentUUID("ledger", scope.AccountID+":"+reference+":"+original.Kind)
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.ledger_entries(id,tenant_id,country,account_identity_id,reference_id,kind,gross_minor,commission_minor,tax_minor,net_minor,currency,calculation_version,available_at,created_at,source_kind,source_snapshot,source_fingerprint) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17) ON CONFLICT(account_identity_id,reference_id,kind) DO NOTHING`, id, scope.TenantID, scope.Country, scope.AccountID, reference, original.Kind, original.GrossMinor, original.CommissionMinor, original.TaxMinor, original.NetMinor, original.Currency, original.CalculationVersion, now.Add(policy.settlementCooling), now, original.SourceKind, original.SourceSnapshot, original.SourceFingerprint)
	if err != nil {
		return LedgerEntry{}, false, mapFulfillmentError(err)
	}
	stored, err := loadPostgresLedgerEntry(ctx, tx, scope.TenantID, scope.Country, scope.AccountID, reference, original.Kind)
	if err != nil {
		return LedgerEntry{}, false, err
	}
	entries, err := payoutEntries(ctx, tx, scope.TenantID, scope.Country, scope.AccountID, []string{stored.ID})
	if err != nil {
		return LedgerEntry{}, false, err
	}
	if entries[0].SourceFingerprint != original.SourceFingerprint {
		return LedgerEntry{}, false, ErrConflict
	}
	_, _, validator := s.payoutConfiguration.current()
	if validator == nil {
		return LedgerEntry{}, false, ErrPayoutAuthority
	}
	if _, err = validator(ctx, tx, scope, entries); err != nil {
		return LedgerEntry{}, false, err
	}
	return stored, true, nil
}

// RunSettlementAccrualOnce makes one bounded recoverable source credit. The
// cursor wraps after every complete pass; a source completing behind the cursor
// is picked up on a later pass. Failed/zero-payable sources retain durable retry
// records and cannot monopolize discovery. No provider is needed to record debt.
func (s *PostgresService) RunSettlementAccrualOnce(ctx context.Context) (bool, error) {
	_, _, validator := s.payoutConfiguration.current()
	if validator == nil {
		return false, ErrPayoutAuthority
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var locked bool
	if err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('settlement-accrual-scan',0))`).Scan(&locked); err != nil || !locked {
		return false, err
	}
	var cursor string
	var next time.Time
	if err = tx.QueryRow(ctx, `SELECT cursor_key,next_scan_at FROM fulfillment.settlement_accrual_scan WHERE id FOR UPDATE`).Scan(&cursor, &next); err != nil {
		return false, err
	}
	now := s.Now()
	if next.After(now) {
		return false, nil
	}
	candidates, err := settlementsource.DiscoverSupplierSources(ctx, tx, cursor, 50)
	if err != nil {
		return false, err
	}
	if len(candidates) == 0 {
		_, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_accrual_scan SET cursor_key='',next_scan_at=$1,updated_at=$2 WHERE id`, now.Add(5*time.Second), now)
		if err != nil {
			return false, err
		}
		return false, tx.Commit(ctx)
	}
	for _, candidate := range candidates {
		cursor = candidate.Key
		_, err = tx.Exec(ctx, `INSERT INTO fulfillment.settlement_accrual_attempts(source_key,tenant_id,country,source_kind,source_id,account_identity_id,status,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,'RETRY',$7,$7,$7) ON CONFLICT(source_key) DO NOTHING`, candidate.Key, candidate.TenantID, candidate.Country, candidate.SourceKind, candidate.SourceID, candidate.AccountID, now)
		if err != nil {
			return false, err
		}
		var due time.Time
		var state string
		if err = tx.QueryRow(ctx, `SELECT next_attempt_at,status FROM fulfillment.settlement_accrual_attempts WHERE source_key=$1 FOR UPDATE`, cursor).Scan(&due, &state); err != nil {
			return false, err
		}
		if due.After(now) || state == "CREDITED" || state == "ZERO_PAYABLE" {
			continue
		}
		// A savepoint keeps a bad source or a temporary source-owner outage from
		// losing the attempt journal or moving the cursor backwards after restart.
		nested, err := tx.Begin(ctx)
		if err != nil {
			return false, err
		}
		entry, payable, sourceErr := s.seedSupplierInTransaction(ctx, nested, settlementsource.Scope{TenantID: candidate.TenantID, Country: candidate.Country, AccountID: candidate.AccountID, ApplicationRole: "VENDOR"}, candidate.SourceKind, candidate.SourceID)
		if sourceErr != nil {
			if err = nested.Rollback(ctx); err != nil {
				return false, err
			}
		} else {
			if err = nested.Commit(ctx); err != nil {
				return false, err
			}
		}
		state, code, backoff := "CREDITED", "", time.Duration(0)
		if sourceErr != nil {
			state, code, backoff = "RETRY", "SOURCE_AUTHORITY_UNAVAILABLE", time.Minute
			if errors.Is(sourceErr, settlementsource.ErrIneligible) || errors.Is(sourceErr, settlementsource.ErrInvalid) || errors.Is(sourceErr, ErrConflict) || errors.Is(sourceErr, ErrPayoutAuthority) {
				state, code, backoff = "REQUIRES_REVIEW", "SOURCE_EVIDENCE_INELIGIBLE", time.Hour
			}
		} else if !payable {
			state = "ZERO_PAYABLE"
		}
		var ledger any
		if payable && sourceErr == nil {
			ledger = entry.ID
		}
		if _, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_accrual_attempts SET status=$2,attempt_count=attempt_count+1,last_error_code=$3,next_attempt_at=$4,ledger_entry_id=$5,updated_at=$6 WHERE source_key=$1`, cursor, state, code, now.Add(backoff), ledger, now); err != nil {
			return false, err
		}
		if _, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_accrual_scan SET cursor_key=$1,next_scan_at=$2,updated_at=$2 WHERE id`, cursor, now); err != nil {
			return false, err
		}
		return true, tx.Commit(ctx)
	}
	if _, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_accrual_scan SET cursor_key=$1,next_scan_at=$2,updated_at=$2 WHERE id`, cursor, now); err != nil {
		return false, err
	}
	return false, tx.Commit(ctx)
}
