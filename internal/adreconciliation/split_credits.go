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

type SplitCreditRequest struct {
	ChangeID, TenantID, CountryCode, RequestedBy, ApprovedBy, Reason string
	Provider, PublisherID, SettlementAccountID                       string
	PublisherRemittanceReference, AccountConfirmationReference       string
}

func (r SplitCreditRequest) scope() adcashevidence.Scope {
	return adcashevidence.Scope{TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID}
}

func (r SplitCreditRequest) valid() bool {
	return r.CountryCode == "IN" && ValidChangeID(r.ChangeID) && (ApplyRequest{ChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode,
		RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID,
		RemittanceReference: r.PublisherRemittanceReference, BankMovementReference: r.AccountConfirmationReference}).valid()
}

func splitCreditFingerprint(r SplitCreditRequest) string {
	body, _ := json.Marshal([]string{"advertising-split-credit-settlement/v1", r.ChangeID, r.TenantID, r.CountryCode, r.Provider, r.PublisherID, r.SettlementAccountID,
		r.PublisherRemittanceReference, r.AccountConfirmationReference, r.RequestedBy, r.ApprovedBy, r.Reason})
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:])
}

// SplitCreditReceipt records one earning and its complete set of actual bank
// credits. AccountConfirmationReference identifies the signed bundle, not an
// aggregate bank movement. Gross and actual cash remain separate amounts.
type SplitCreditReceipt struct {
	ChangeID                     string                            `json:"change_id"`
	TenantID                     string                            `json:"tenant_id"`
	CountryCode                  string                            `json:"country_code"`
	Provider                     string                            `json:"provider"`
	PublisherID                  string                            `json:"publisher_id"`
	SettlementAccountID          string                            `json:"settlement_account_id"`
	PublisherAuthorityID         string                            `json:"publisher_authority_id"`
	PublisherRemittanceReference string                            `json:"publisher_remittance_reference"`
	PublisherEvidenceSHA256      string                            `json:"publisher_evidence_sha256"`
	PublisherFinalizedAt         time.Time                         `json:"publisher_finalized_at"`
	AccountAuthorityID           string                            `json:"account_authority_id"`
	AccountConfirmationReference string                            `json:"account_confirmation_reference"`
	AccountEvidenceSHA256        string                            `json:"account_evidence_sha256"`
	AccountFinalizedAt           time.Time                         `json:"account_finalized_at"`
	Currency                     string                            `json:"currency"`
	CashAmountMinor              int64                             `json:"cash_amount_minor"`
	GrossAmountMinor             int64                             `json:"gross_amount_minor"`
	Transfers                    []adcashevidence.SplitTransfer    `json:"transfers"`
	Credits                      []adcashevidence.SplitCredit      `json:"credits"`
	Deductions                   []adcashevidence.NettingDeduction `json:"deductions"`
	SourceID                     string                            `json:"source_id"`
	RecordedAt                   time.Time                         `json:"recorded_at"`
}

func (s *Service) SupportsSplitCredits() bool {
	if s == nil {
		return false
	}
	_, ok := s.reader.(adcashevidence.SplitCreditReader)
	return ok
}

func (s *Service) ReadySplitCredits(ctx context.Context) error {
	if !s.SupportsSplitCredits() || s.pool == nil {
		return ErrUnavailable
	}
	if err := s.Ready(ctx); err != nil {
		return err
	}
	if err := nettingReady(ctx, s.pool); err != nil {
		return err
	}
	return splitCreditReady(ctx, s.pool)
}

func splitCreditReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) error {
	return splitCreditAccessReady(ctx, db, true)
}

func splitCreditAccessReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, write bool) error {
	var ready bool
	err := db.QueryRow(ctx, `SELECT current_user='planext4u_admin_runtime'
 AND has_table_privilege('configuration.advertising_split_credit_settlements','SELECT')
 AND (NOT $1 OR has_table_privilege('configuration.advertising_split_credit_settlements','INSERT'))
 AND NOT has_table_privilege('configuration.advertising_split_credit_settlements','UPDATE,DELETE,TRUNCATE,TRIGGER')
 AND NOT has_any_column_privilege('configuration.advertising_split_credit_settlements','UPDATE')
 AND has_table_privilege('configuration.advertising_split_bank_credits','SELECT')
 AND NOT has_table_privilege('configuration.advertising_split_bank_credits','INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER')
 AND NOT has_any_column_privilege('configuration.advertising_split_bank_credits','UPDATE')
 AND has_table_privilege('configuration.advertising_split_credit_recoveries','SELECT')
 AND NOT has_table_privilege('configuration.advertising_split_credit_recoveries','INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER')
 AND NOT has_any_column_privilege('configuration.advertising_split_credit_recoveries','UPDATE')
 AND (SELECT count(*)=9 FROM pg_trigger WHERE NOT tgisinternal AND tgenabled IN('O','A') AND (
  tgrelid='configuration.advertising_split_credit_settlements'::regclass AND (
   tgname='advertising_split_credit_validate' AND tgtype=7 AND tgfoid=to_regprocedure('configuration.validate_advertising_split_credit_settlement()') OR
   tgname='advertising_split_credit_publish' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.publish_advertising_split_credit_settlement()') OR
   tgname='advertising_split_credit_geographic_fence' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.fence_advertising_geographic_cash()') OR
   tgname='advertising_split_credit_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_split_credit_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()')) OR
  tgrelid='configuration.advertising_split_bank_credits'::regclass AND (
   tgname='advertising_split_bank_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_split_bank_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()')) OR
  tgrelid='configuration.advertising_split_credit_recoveries'::regclass AND (
   tgname='advertising_split_recovery_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_split_recovery_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()'))))`, write).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrForbidden
	}
	return nil
}

const splitCreditColumns = `change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,
 publisher_authority_id,publisher_reference,publisher_evidence_sha256,publisher_finalized_at,
 account_authority_id,account_reference,account_evidence_sha256,account_finalized_at,currency,cash_amount_minor,gross_amount_minor,
 publisher_claims,account_claims,source_id,recorded_at,request_sha256`

func scanSplitCredit(row interface{ Scan(...any) error }) (SplitCreditReceipt, string, error) {
	var r SplitCreditReceipt
	var publisherRaw, accountRaw []byte
	var fingerprint string
	err := row.Scan(&r.ChangeID, &r.TenantID, &r.CountryCode, &r.Provider, &r.PublisherID, &r.SettlementAccountID,
		&r.PublisherAuthorityID, &r.PublisherRemittanceReference, &r.PublisherEvidenceSHA256, &r.PublisherFinalizedAt,
		&r.AccountAuthorityID, &r.AccountConfirmationReference, &r.AccountEvidenceSHA256, &r.AccountFinalizedAt, &r.Currency, &r.CashAmountMinor, &r.GrossAmountMinor,
		&publisherRaw, &accountRaw, &r.SourceID, &r.RecordedAt, &fingerprint)
	if err != nil {
		return SplitCreditReceipt{}, "", err
	}
	var publisher adcashevidence.SplitRemittanceClaims
	var account adcashevidence.SplitCreditConfirmationClaims
	if json.Unmarshal(publisherRaw, &publisher) != nil || json.Unmarshal(accountRaw, &account) != nil {
		return SplitCreditReceipt{}, "", ErrEvidence
	}
	r.Transfers, r.Deductions, r.Credits = publisher.Transfers, publisher.Deductions, account.Credits
	return r, fingerprint, nil
}

func findSplitCredit(ctx context.Context, tx pgx.Tx, req SplitCreditRequest, fingerprint string) (SplitCreditReceipt, bool, error) {
	r, old, err := scanSplitCredit(tx.QueryRow(ctx, `SELECT `+splitCreditColumns+` FROM configuration.advertising_split_credit_settlements
 WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`, req.ChangeID, req.TenantID, req.CountryCode))
	if errors.Is(err, pgx.ErrNoRows) {
		return SplitCreditReceipt{}, false, nil
	}
	if err != nil {
		return SplitCreditReceipt{}, false, err
	}
	if old != fingerprint {
		return SplitCreditReceipt{}, false, ErrConflict
	}
	return r, true, nil
}

// ApplySplitCredits atomically records one publisher earning, every actual
// credit, prior correction capacities and approval finalization. Source reads
// occur after releasing preflight's connection. Exact replay needs no source I/O.
func (s *Service) ApplySplitCredits(ctx context.Context, req SplitCreditRequest, guard, finalize Guard) (SplitCreditReceipt, error) {
	if guard == nil || finalize == nil {
		return SplitCreditReceipt{}, ErrForbidden
	}
	if !req.valid() {
		return SplitCreditReceipt{}, ErrInvalid
	}
	if !s.SupportsSplitCredits() || s.pool == nil {
		return SplitCreditReceipt{}, ErrUnavailable
	}
	fingerprint := splitCreditFingerprint(req)
	preflight, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return SplitCreditReceipt{}, err
	}
	if err = guard(ctx, preflight); err != nil {
		_ = preflight.Rollback(ctx)
		return SplitCreditReceipt{}, err
	}
	existing, found, err := findSplitCredit(ctx, preflight, req, fingerprint)
	_ = preflight.Rollback(ctx)
	if err != nil || found {
		return existing, err
	}
	evidenceCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	reader := s.reader.(adcashevidence.SplitCreditReader)
	pLookup := adcashevidence.Lookup{Scope: req.scope(), Reference: req.PublisherRemittanceReference}
	aLookup := adcashevidence.Lookup{Scope: req.scope(), Reference: req.AccountConfirmationReference}
	publisher, err := reader.ReadSplitRemittance(evidenceCtx, pLookup)
	if err != nil {
		return SplitCreditReceipt{}, evidenceError(err)
	}
	if !publisher.ValidFor(pLookup) {
		return SplitCreditReceipt{}, ErrEvidence
	}
	account, err := reader.ReadSplitCreditConfirmation(evidenceCtx, aLookup)
	if err != nil {
		return SplitCreditReceipt{}, evidenceError(err)
	}
	if !(adcashevidence.SplitDeposit{Publisher: publisher, Account: account}).ValidFor(pLookup, aLookup) {
		return SplitCreditReceipt{}, ErrEvidence
	}
	pubClaims, accountClaims := publisher.CanonicalClaims(), account.CanonicalClaims()
	pubSHA, err := adcashevidence.SplitRemittanceFingerprint(pubClaims)
	if err != nil || pubSHA != publisher.EvidenceSHA256 {
		return SplitCreditReceipt{}, ErrEvidence
	}
	accountSHA, err := adcashevidence.SplitCreditConfirmationFingerprint(accountClaims)
	if err != nil || accountSHA != account.EvidenceSHA256 {
		return SplitCreditReceipt{}, ErrEvidence
	}
	pubJSON, err := json.Marshal(pubClaims)
	if err != nil {
		return SplitCreditReceipt{}, ErrEvidence
	}
	accountJSON, err := json.Marshal(accountClaims)
	if err != nil {
		return SplitCreditReceipt{}, ErrEvidence
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return SplitCreditReceipt{}, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return SplitCreditReceipt{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('advertising-netting-geography-v1',0))`); err != nil {
		return SplitCreditReceipt{}, err
	}
	if err = nettingReady(ctx, tx); err != nil {
		return SplitCreditReceipt{}, err
	}
	if err = splitCreditReady(ctx, tx); err != nil {
		return SplitCreditReceipt{}, err
	}
	receipt, _, err := scanSplitCredit(tx.QueryRow(ctx, `INSERT INTO configuration.advertising_split_credit_settlements
 (change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,
 publisher_authority_id,publisher_reference,publisher_evidence_sha256,publisher_finalized_at,
 account_authority_id,account_reference,account_evidence_sha256,account_finalized_at,currency,cash_amount_minor,gross_amount_minor,publisher_claims,account_claims)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)
 ON CONFLICT DO NOTHING RETURNING `+splitCreditColumns,
		req.ChangeID, req.TenantID, req.CountryCode, req.Provider, req.PublisherID, req.SettlementAccountID, req.RequestedBy, req.ApprovedBy, fingerprint,
		publisher.AuthorityID, publisher.Reference, publisher.EvidenceSHA256, publisher.FinalizedAt,
		account.AuthorityID, account.Reference, account.EvidenceSHA256, account.FinalizedAt, publisher.Currency, publisher.AmountMinor, publisher.GrossAmountMinor, pubJSON, accountJSON))
	if errors.Is(err, pgx.ErrNoRows) {
		if err = guard(ctx, tx); err != nil {
			return SplitCreditReceipt{}, err
		}
		receipt, found, err := findSplitCredit(ctx, tx, req, fingerprint)
		if err == nil && !found {
			err = ErrConflict
		}
		return receipt, err
	}
	if err != nil {
		return SplitCreditReceipt{}, cashWriteError(err)
	}
	if err = finalize(ctx, tx); err != nil {
		return SplitCreditReceipt{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return SplitCreditReceipt{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return SplitCreditReceipt{}, err
	}
	return receipt, nil
}
