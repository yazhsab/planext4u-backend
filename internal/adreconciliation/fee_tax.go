package adreconciliation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
)

// FeeTaxRequest accepts references and the reviewed revision, never operator
// supplied monetary amounts or source classifications. Revision zero denotes
// an original without an accepted fee/tax statement.
type FeeTaxRequest struct {
	ChangeID, OriginalChangeID, TenantID, CountryCode string
	Provider, PublisherID, SettlementAccountID        string
	StatementReference, ConfirmationReference         string
	RequestedBy, ApprovedBy, Reason                   string
	ExpectedRevision                                  int64
}

func (r FeeTaxRequest) scope() adcashevidence.Scope {
	return adcashevidence.Scope{TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID}
}
func (r FeeTaxRequest) valid() bool {
	return r.CountryCode == "IN" && ValidChangeID(r.ChangeID) && ValidChangeID(r.OriginalChangeID) && r.ChangeID != r.OriginalChangeID &&
		r.ExpectedRevision >= 0 && r.ExpectedRevision < 10000 && (ApplyRequest{ChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode,
		Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID, RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason,
		RemittanceReference: r.StatementReference, BankMovementReference: r.ConfirmationReference}).valid()
}
func feeTaxFingerprint(r FeeTaxRequest) string {
	body, _ := json.Marshal([]string{"advertising-fee-tax-statement/v1", r.ChangeID, r.OriginalChangeID, r.TenantID, r.CountryCode, r.Provider, r.PublisherID, r.SettlementAccountID,
		r.StatementReference, r.ConfirmationReference, strconv.FormatInt(r.ExpectedRevision, 10), r.RequestedBy, r.ApprovedBy, r.Reason})
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:])
}

// FeeTaxReceipt discloses costs under NET_SETTLED_CASH. Gross, tax receivables
// and net-after-expense arithmetic do not create spendable cash or a payout.
type FeeTaxReceipt struct {
	ChangeID                   string    `json:"change_id"`
	OriginalChangeID           string    `json:"original_change_id"`
	TenantID                   string    `json:"tenant_id"`
	CountryCode                string    `json:"country_code"`
	Provider                   string    `json:"provider"`
	PublisherID                string    `json:"publisher_id"`
	SettlementAccountID        string    `json:"settlement_account_id"`
	Revision                   int64     `json:"revision"`
	PreviousChangeID           *string   `json:"previous_change_id,omitempty"`
	RequestedBy                string    `json:"requested_by"`
	ApprovedBy                 string    `json:"approved_by"`
	StatementAuthorityID       string    `json:"statement_authority_id"`
	StatementReference         string    `json:"statement_reference"`
	StatementEvidenceSHA256    string    `json:"statement_evidence_sha256"`
	ConfirmationAuthorityID    string    `json:"confirmation_authority_id"`
	ConfirmationReference      string    `json:"confirmation_reference"`
	ConfirmationEvidenceSHA256 string    `json:"confirmation_evidence_sha256"`
	AccountingPolicyReference  string    `json:"accounting_policy_reference"`
	RecognitionBasis           string    `json:"recognition_basis"`
	Currency                   string    `json:"currency"`
	GrossAmountMinor           int64     `json:"gross_amount_minor"`
	CashAmountMinor            int64     `json:"cash_amount_minor"`
	OriginalAccountingMinor    int64     `json:"original_accounting_minor"`
	FeeExpenseMinor            int64     `json:"fee_expense_minor"`
	TaxExpenseMinor            int64     `json:"tax_expense_minor"`
	TaxReceivableMinor         int64     `json:"tax_receivable_minor"`
	StatementFinalizedAt       time.Time `json:"statement_finalized_at"`
	ConfirmedAt                time.Time `json:"confirmed_at"`
	RecordedAt                 time.Time `json:"recorded_at"`
}

func (s *Service) SupportsFeeTax() bool {
	if s == nil {
		return false
	}
	_, ok := s.reader.(adcashevidence.FeeTaxReader)
	return ok
}
func (s *Service) ReadyFeeTax(ctx context.Context) error {
	if s == nil || s.pool == nil || !s.SupportsFeeTax() {
		return ErrUnavailable
	}
	if err := s.Ready(ctx); err != nil {
		return err
	}
	return feeTaxReady(ctx, s.pool)
}
func feeTaxReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) error {
	var ready bool
	if err := db.QueryRow(ctx, `SELECT current_user='planext4u_admin_runtime' AND configuration.advertising_fee_tax_ready()
 AND has_function_privilege(current_user,'configuration.advertising_fee_tax_facts(uuid,text,text)','EXECUTE')`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return ErrForbidden
	}
	return nil
}

const feeTaxColumns = `change_id,original_change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,revision,previous_change_id,
 requested_by,approved_by,statement_authority_id,statement_reference,statement_evidence_sha256,
 confirmation_authority_id,confirmation_reference,confirmation_evidence_sha256,statement_claims,confirmation_claims,recorded_at,request_sha256`

func scanFeeTax(row interface{ Scan(...any) error }) (FeeTaxReceipt, string, error) {
	var r FeeTaxReceipt
	var p, a []byte
	var fingerprint string
	err := row.Scan(&r.ChangeID, &r.OriginalChangeID, &r.TenantID, &r.CountryCode, &r.Provider, &r.PublisherID, &r.SettlementAccountID, &r.Revision, &r.PreviousChangeID,
		&r.RequestedBy, &r.ApprovedBy, &r.StatementAuthorityID, &r.StatementReference, &r.StatementEvidenceSHA256,
		&r.ConfirmationAuthorityID, &r.ConfirmationReference, &r.ConfirmationEvidenceSHA256, &p, &a, &r.RecordedAt, &fingerprint)
	if err != nil {
		return FeeTaxReceipt{}, "", err
	}
	var pc adcashevidence.FeeTaxStatementClaims
	var ac adcashevidence.FeeTaxConfirmationClaims
	if !decodeOriginal(p, &pc) || !decodeOriginal(a, &ac) {
		return FeeTaxReceipt{}, "", ErrEvidence
	}
	totals, err := pc.Totals()
	if err != nil {
		return FeeTaxReceipt{}, "", ErrEvidence
	}
	r.AccountingPolicyReference, r.RecognitionBasis, r.Currency = ac.AccountingPolicyReference, ac.RecognitionBasis, pc.Currency
	r.GrossAmountMinor, r.CashAmountMinor, r.OriginalAccountingMinor = totals.GrossAmountMinor, totals.CashAmountMinor, pc.Original.AccountingAmountMinor
	r.FeeExpenseMinor, r.TaxExpenseMinor, r.TaxReceivableMinor = totals.FeeExpenseMinor, totals.TaxExpenseMinor, totals.TaxReceivableMinor
	r.StatementFinalizedAt, r.ConfirmedAt = pc.FinalizedAt, ac.ConfirmedAt
	return r, fingerprint, nil
}

func currentFeeTax(ctx context.Context, tx pgx.Tx, originalID string, scope adcashevidence.Scope) (int64, *string, error) {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT configuration.advertising_fee_tax_facts($1,$2,$3)`, scope.TenantID, scope.CountryCode, originalID).Scan(&raw); err != nil {
		return 0, nil, err
	}
	if len(raw) == 0 {
		return 0, nil, nil
	}
	var head struct {
		ChangeID    string `json:"change_id"`
		Revision    int64  `json:"revision"`
		Unsupported bool   `json:"unsupported"`
	}
	if json.Unmarshal(raw, &head) != nil || head.Unsupported || !ValidChangeID(head.ChangeID) || head.Revision < 1 || head.Revision > 10000 {
		return 0, nil, ErrEvidence
	}
	return head.Revision, &head.ChangeID, nil
}

func findFeeTax(ctx context.Context, tx pgx.Tx, r FeeTaxRequest, fingerprint string) (FeeTaxReceipt, bool, error) {
	v, fp, err := scanFeeTax(tx.QueryRow(ctx, `SELECT `+feeTaxColumns+` FROM configuration.advertising_fee_tax_statements WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`, r.ChangeID, r.TenantID, r.CountryCode))
	if errors.Is(err, pgx.ErrNoRows) {
		return FeeTaxReceipt{}, false, nil
	}
	if err != nil {
		return FeeTaxReceipt{}, false, err
	}
	if fp != fingerprint {
		return FeeTaxReceipt{}, false, ErrConflict
	}
	if _, _, err = currentFeeTax(ctx, tx, r.OriginalChangeID, r.scope()); err != nil {
		return FeeTaxReceipt{}, false, err
	}
	return v, true, nil
}

func (s *Service) feeTaxPreflight(ctx context.Context, r FeeTaxRequest, fingerprint string, guard Guard) (FeeTaxReceipt, feeTaxOriginal, bool, error) {
	var original feeTaxOriginal
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return FeeTaxReceipt{}, original, false, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return FeeTaxReceipt{}, original, false, err
	}
	if err = feeTaxReady(ctx, tx); err != nil {
		return FeeTaxReceipt{}, original, false, err
	}
	v, found, err := findFeeTax(ctx, tx, r, fingerprint)
	if found || err != nil {
		if err == nil {
			err = guard(ctx, tx)
		}
		return v, original, found, err
	}
	original, err = readFeeTaxOriginal(ctx, tx, r.OriginalChangeID, r.scope())
	if err != nil {
		return FeeTaxReceipt{}, original, false, err
	}
	revision, _, err := currentFeeTax(ctx, tx, r.OriginalChangeID, r.scope())
	if err == nil && revision != r.ExpectedRevision {
		err = ErrConflict
	}
	return FeeTaxReceipt{}, original, false, err
}

// ApplyFeeTax commits immutable source evidence, revision lineage and the
// supplied independent approval/audit finalizer together. Source I/O runs with
// no owner connection held. Exact recovery during a source outage rechecks the
// live guard and intact owner history without consuming another revision.
func (s *Service) ApplyFeeTax(ctx context.Context, r FeeTaxRequest, guard, finalize Guard) (FeeTaxReceipt, error) {
	if guard == nil || finalize == nil {
		return FeeTaxReceipt{}, ErrForbidden
	}
	if ctx == nil || !r.valid() {
		return FeeTaxReceipt{}, ErrInvalid
	}
	if s == nil || s.pool == nil || !s.SupportsFeeTax() {
		return FeeTaxReceipt{}, ErrUnavailable
	}
	fingerprint := feeTaxFingerprint(r)
	v, original, found, err := s.feeTaxPreflight(ctx, r, fingerprint, guard)
	if err != nil || found {
		return v, err
	}
	evidenceCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	reader := s.reader.(adcashevidence.FeeTaxReader)
	pl := adcashevidence.Lookup{Scope: r.scope(), Reference: r.StatementReference}
	al := adcashevidence.Lookup{Scope: r.scope(), Reference: r.ConfirmationReference}
	p, err := reader.ReadFeeTaxStatement(evidenceCtx, pl)
	if err != nil {
		return FeeTaxReceipt{}, evidenceError(err)
	}
	if !p.ValidFor(pl) || !original.matches(p.CanonicalClaims()) {
		return FeeTaxReceipt{}, ErrEvidence
	}
	a, err := reader.ReadFeeTaxConfirmation(evidenceCtx, al)
	if err != nil {
		return FeeTaxReceipt{}, evidenceError(err)
	}
	if !(adcashevidence.FeeTaxBreakdown{Statement: p, Confirmation: a}).ValidFor(pl, al) {
		return FeeTaxReceipt{}, ErrEvidence
	}
	praw, err := json.Marshal(p.CanonicalClaims())
	if err != nil {
		return FeeTaxReceipt{}, ErrEvidence
	}
	araw, err := json.Marshal(a.CanonicalClaims())
	if err != nil {
		return FeeTaxReceipt{}, ErrEvidence
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return FeeTaxReceipt{}, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return FeeTaxReceipt{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('advertising-netting-geography-v1',0));`); err != nil {
		return FeeTaxReceipt{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('franchise:'||$1||':'||$2,0))`, r.TenantID, r.CountryCode); err != nil {
		return FeeTaxReceipt{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return FeeTaxReceipt{}, err
	}
	if err = feeTaxReady(ctx, tx); err != nil {
		return FeeTaxReceipt{}, err
	}
	v, found, err = findFeeTax(ctx, tx, r, fingerprint)
	if err != nil || found {
		return v, err
	}
	original, err = readFeeTaxOriginal(ctx, tx, r.OriginalChangeID, r.scope())
	if err != nil {
		return FeeTaxReceipt{}, err
	}
	if !original.matches(p.CanonicalClaims()) {
		return FeeTaxReceipt{}, ErrEvidence
	}
	revision, previous, err := currentFeeTax(ctx, tx, r.OriginalChangeID, r.scope())
	if err != nil {
		return FeeTaxReceipt{}, err
	}
	if revision != r.ExpectedRevision {
		return FeeTaxReceipt{}, ErrConflict
	}
	v, _, err = scanFeeTax(tx.QueryRow(ctx, `INSERT INTO configuration.advertising_fee_tax_statements
 (change_id,original_change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,revision,previous_change_id,
 requested_by,approved_by,reason,request_sha256,statement_authority_id,statement_reference,statement_evidence_sha256,
 confirmation_authority_id,confirmation_reference,confirmation_evidence_sha256,statement_claims,confirmation_claims)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21) RETURNING `+feeTaxColumns,
		r.ChangeID, r.OriginalChangeID, r.TenantID, r.CountryCode, r.Provider, r.PublisherID, r.SettlementAccountID, revision+1, previous,
		r.RequestedBy, r.ApprovedBy, r.Reason, fingerprint, p.AuthorityID, p.Reference, p.EvidenceSHA256, a.AuthorityID, a.Reference, a.EvidenceSHA256, praw, araw))
	if err != nil {
		return FeeTaxReceipt{}, cashWriteError(err)
	}
	if err = finalize(ctx, tx); err != nil {
		return FeeTaxReceipt{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return FeeTaxReceipt{}, err
	}
	if err = feeTaxReady(ctx, tx); err != nil {
		return FeeTaxReceipt{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return FeeTaxReceipt{}, err
	}
	return v, nil
}
