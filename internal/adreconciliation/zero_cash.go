package adreconciliation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
)

type ZeroCashRequest struct {
	ChangeID, TenantID, CountryCode, RequestedBy, ApprovedBy, Reason string
	Provider, PublisherID, SettlementAccountID                       string
	PublisherSettlementReference, AccountConfirmationReference       string
}

func (r ZeroCashRequest) scope() adcashevidence.Scope {
	return adcashevidence.Scope{TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID}
}
func (r ZeroCashRequest) valid() bool {
	return r.CountryCode == "IN" && ValidChangeID(r.ChangeID) && (ApplyRequest{ChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode,
		RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID,
		RemittanceReference: r.PublisherSettlementReference, BankMovementReference: r.AccountConfirmationReference}).valid()
}
func zeroCashFingerprint(r ZeroCashRequest) string {
	body, _ := json.Marshal([]string{"advertising-zero-cash-settlement/v1", r.ChangeID, r.TenantID, r.CountryCode, r.Provider, r.PublisherID, r.SettlementAccountID,
		r.PublisherSettlementReference, r.AccountConfirmationReference, r.RequestedBy, r.ApprovedBy, r.Reason})
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:])
}

// ZeroCashReceipt records final earnings fully offset by earlier corrections.
// It is never a Receipt or a bank movement, and its gross amount is not cash.
type ZeroCashReceipt struct {
	ChangeID                     string                            `json:"change_id"`
	TenantID                     string                            `json:"tenant_id"`
	CountryCode                  string                            `json:"country_code"`
	Provider                     string                            `json:"provider"`
	PublisherID                  string                            `json:"publisher_id"`
	SettlementAccountID          string                            `json:"settlement_account_id"`
	PublisherAuthorityID         string                            `json:"publisher_authority_id"`
	PublisherSettlementReference string                            `json:"publisher_settlement_reference"`
	PublisherEvidenceSHA256      string                            `json:"publisher_evidence_sha256"`
	PublisherFinalizedAt         time.Time                         `json:"publisher_finalized_at"`
	AccountAuthorityID           string                            `json:"account_authority_id"`
	AccountConfirmationReference string                            `json:"account_confirmation_reference"`
	AccountEvidenceSHA256        string                            `json:"account_evidence_sha256"`
	AccountFinalizedAt           time.Time                         `json:"account_finalized_at"`
	Currency                     string                            `json:"currency"`
	GrossAmountMinor             int64                             `json:"gross_amount_minor"`
	Deductions                   []adcashevidence.NettingDeduction `json:"deductions"`
	SourceID                     string                            `json:"source_id"`
	RecordedAt                   time.Time                         `json:"recorded_at"`
}

func (s *Service) SupportsZeroCash() bool {
	if s == nil {
		return false
	}
	_, ok := s.reader.(adcashevidence.ZeroCashReader)
	return ok
}
func (s *Service) ReadyZeroCash(ctx context.Context) error {
	if !s.SupportsZeroCash() || s.pool == nil {
		return ErrUnavailable
	}
	if err := s.Ready(ctx); err != nil {
		return err
	}
	if err := nettingReady(ctx, s.pool); err != nil {
		return err
	}
	return zeroCashReady(ctx, s.pool)
}

func zeroCashReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) error {
	return zeroCashAccessReady(ctx, db, true)
}
func zeroCashAccessReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, write bool) error {
	var allowed bool
	err := db.QueryRow(ctx, `SELECT current_user='planext4u_admin_runtime'
 AND has_table_privilege('configuration.advertising_zero_cash_settlements','SELECT')
 AND (NOT $1 OR has_table_privilege('configuration.advertising_zero_cash_settlements','INSERT'))
 AND NOT has_table_privilege('configuration.advertising_zero_cash_settlements','UPDATE,DELETE,TRUNCATE,TRIGGER')
 AND NOT has_any_column_privilege('configuration.advertising_zero_cash_settlements','UPDATE')
 AND has_table_privilege('configuration.advertising_zero_cash_recoveries','SELECT')
 AND NOT has_table_privilege('configuration.advertising_zero_cash_recoveries','INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER')
 AND NOT has_any_column_privilege('configuration.advertising_zero_cash_recoveries','UPDATE')
 AND has_table_privilege('configuration.advertising_accounting_receipts','SELECT')
 AND (to_regprocedure('configuration.advertising_recovery_facts(uuid,text,text)') IS NULL OR EXISTS(
  SELECT FROM pg_trigger WHERE NOT tgisinternal AND tgenabled IN('O','A') AND tgtype=5
   AND tgrelid='configuration.advertising_zero_cash_settlements'::regclass AND tgname='advertising_zero_cash_geographic_fence'
   AND tgfoid=to_regprocedure('configuration.fence_advertising_geographic_cash()')))
 AND (SELECT count(*)=6 FROM pg_trigger WHERE NOT tgisinternal AND tgenabled IN('O','A') AND (
  tgrelid='configuration.advertising_zero_cash_settlements'::regclass AND (
   tgname='advertising_zero_cash_validate' AND tgtype=7 AND tgfoid=to_regprocedure('configuration.validate_advertising_zero_cash_settlement()') OR
   tgname='advertising_zero_cash_publish' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.publish_advertising_zero_cash_settlement()') OR
   tgname='advertising_zero_cash_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_zero_cash_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()')) OR
  tgrelid='configuration.advertising_zero_cash_recoveries'::regclass AND (
   tgname='advertising_zero_recoveries_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_zero_recoveries_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()'))))`, write).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	return nil
}

const zeroCashColumns = `change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,
 publisher_authority_id,publisher_reference,publisher_evidence_sha256,publisher_finalized_at,
 account_authority_id,account_reference,account_evidence_sha256,account_finalized_at,currency,gross_amount_minor,publisher_claims,source_id,recorded_at,request_sha256`

func scanZeroCash(row interface{ Scan(...any) error }, remaining ...*int64) (ZeroCashReceipt, string, error) {
	var r ZeroCashReceipt
	var raw []byte
	var fingerprint string
	args := []any{&r.ChangeID, &r.TenantID, &r.CountryCode, &r.Provider, &r.PublisherID, &r.SettlementAccountID,
		&r.PublisherAuthorityID, &r.PublisherSettlementReference, &r.PublisherEvidenceSHA256, &r.PublisherFinalizedAt,
		&r.AccountAuthorityID, &r.AccountConfirmationReference, &r.AccountEvidenceSHA256, &r.AccountFinalizedAt, &r.Currency, &r.GrossAmountMinor, &raw, &r.SourceID, &r.RecordedAt, &fingerprint}
	for _, value := range remaining {
		args = append(args, value)
	}
	err := row.Scan(args...)
	if err != nil {
		return ZeroCashReceipt{}, "", err
	}
	var claims adcashevidence.ZeroCashClaims
	if json.Unmarshal(raw, &claims) != nil {
		return ZeroCashReceipt{}, "", ErrEvidence
	}
	r.Deductions = claims.Deductions
	return r, fingerprint, nil
}

func findZeroCash(ctx context.Context, tx pgx.Tx, req ZeroCashRequest, fingerprint string) (ZeroCashReceipt, bool, error) {
	r, old, err := scanZeroCash(tx.QueryRow(ctx, `SELECT `+zeroCashColumns+` FROM configuration.advertising_zero_cash_settlements WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`, req.ChangeID, req.TenantID, req.CountryCode))
	if errors.Is(err, pgx.ErrNoRows) {
		return ZeroCashReceipt{}, false, nil
	}
	if err != nil {
		return ZeroCashReceipt{}, false, err
	}
	if old != fingerprint {
		return ZeroCashReceipt{}, false, ErrConflict
	}
	return r, true, nil
}

func (s *Service) ApplyZeroCash(ctx context.Context, req ZeroCashRequest, guard, finalize Guard) (ZeroCashReceipt, error) {
	if guard == nil || finalize == nil {
		return ZeroCashReceipt{}, ErrForbidden
	}
	if !req.valid() {
		return ZeroCashReceipt{}, ErrInvalid
	}
	if !s.SupportsZeroCash() || s.pool == nil {
		return ZeroCashReceipt{}, ErrUnavailable
	}
	fingerprint := zeroCashFingerprint(req)
	preflight, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return ZeroCashReceipt{}, err
	}
	if err = guard(ctx, preflight); err != nil {
		_ = preflight.Rollback(ctx)
		return ZeroCashReceipt{}, err
	}
	existing, found, err := findZeroCash(ctx, preflight, req, fingerprint)
	_ = preflight.Rollback(ctx)
	if err != nil || found {
		return existing, err
	}
	// No owner connection is held during the independently signed source reads.
	evidenceCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	reader := s.reader.(adcashevidence.ZeroCashReader)
	pLookup := adcashevidence.Lookup{Scope: req.scope(), Reference: req.PublisherSettlementReference}
	aLookup := adcashevidence.Lookup{Scope: req.scope(), Reference: req.AccountConfirmationReference}
	publisher, err := reader.ReadZeroCashSettlement(evidenceCtx, pLookup)
	if err != nil {
		return ZeroCashReceipt{}, evidenceError(err)
	}
	if !publisher.ValidFor(pLookup) {
		return ZeroCashReceipt{}, ErrEvidence
	}
	account, err := reader.ReadNonCashConfirmation(evidenceCtx, aLookup)
	if err != nil {
		return ZeroCashReceipt{}, evidenceError(err)
	}
	if !(adcashevidence.ConfirmedZeroCashSettlement{Publisher: publisher, Account: account}).ValidFor(pLookup, aLookup) {
		return ZeroCashReceipt{}, ErrEvidence
	}
	pubClaims := publisher.CanonicalClaims()
	accountClaims := account.NonCashConfirmationClaims
	accountClaims.FinalizedAt = accountClaims.FinalizedAt.UTC()
	pubSHA, err := adcashevidence.ZeroCashFingerprint(pubClaims)
	if err != nil || pubSHA != publisher.EvidenceSHA256 {
		return ZeroCashReceipt{}, ErrEvidence
	}
	accountSHA, err := adcashevidence.NonCashConfirmationFingerprint(accountClaims)
	if err != nil || accountSHA != account.EvidenceSHA256 {
		return ZeroCashReceipt{}, ErrEvidence
	}
	pubJSON, err := json.Marshal(pubClaims)
	if err != nil {
		return ZeroCashReceipt{}, ErrEvidence
	}
	accountJSON, err := json.Marshal(accountClaims)
	if err != nil {
		return ZeroCashReceipt{}, ErrEvidence
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ZeroCashReceipt{}, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return ZeroCashReceipt{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('advertising-netting-geography-v1',0))`); err != nil {
		return ZeroCashReceipt{}, err
	}
	if err = nettingReady(ctx, tx); err != nil {
		return ZeroCashReceipt{}, err
	}
	if err = zeroCashReady(ctx, tx); err != nil {
		return ZeroCashReceipt{}, err
	}
	receipt, _, err := scanZeroCash(tx.QueryRow(ctx, `INSERT INTO configuration.advertising_zero_cash_settlements
 (change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,
 publisher_authority_id,publisher_reference,publisher_evidence_sha256,publisher_finalized_at,
 account_authority_id,account_reference,account_evidence_sha256,account_finalized_at,currency,gross_amount_minor,publisher_claims,account_claims)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
 ON CONFLICT DO NOTHING RETURNING `+zeroCashColumns,
		req.ChangeID, req.TenantID, req.CountryCode, req.Provider, req.PublisherID, req.SettlementAccountID, req.RequestedBy, req.ApprovedBy, fingerprint,
		publisher.AuthorityID, publisher.Reference, publisher.EvidenceSHA256, publisher.FinalizedAt, account.AuthorityID, account.Reference, account.EvidenceSHA256, account.FinalizedAt,
		publisher.Currency, publisher.GrossAmountMinor, pubJSON, accountJSON))
	if errors.Is(err, pgx.ErrNoRows) {
		if err = guard(ctx, tx); err != nil {
			return ZeroCashReceipt{}, err
		}
		receipt, found, err := findZeroCash(ctx, tx, req, fingerprint)
		if err == nil && !found {
			err = ErrConflict
		}
		return receipt, err
	}
	if err != nil {
		return ZeroCashReceipt{}, cashWriteError(err)
	}
	if err = finalize(ctx, tx); err != nil {
		return ZeroCashReceipt{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return ZeroCashReceipt{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return ZeroCashReceipt{}, cashWriteError(err)
	}
	return receipt, nil
}
