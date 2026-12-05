// Package adgeography records independently verified postal attribution of
// settled advertising cash. Its owner projection is separate from estimated
// reporting, customer diagnostics, profit costs and payout authorization.
package adgeography

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

var (
	ErrInvalid     = errors.New("invalid geographic advertising revenue request")
	ErrForbidden   = errors.New("current independent geographic revenue authorization is required")
	ErrConflict    = errors.New("advertising geographic revenue revision or source changed")
	ErrEvidence    = errors.New("geographic allocation must match independently verified current cash")
	ErrUnavailable = errors.New("advertising geographic revenue authority unavailable")
)

type Guard func(context.Context, pgx.Tx) error

type Request struct {
	TenantID, Country, ChangeID, OriginalChangeID string
	RequestedBy, ApprovedBy, Reason               string
	AuthorityID, Reference                        string
	ExpectedRevision                              int64
}

type Receipt struct {
	ChangeID         string                          `json:"change_id"`
	OriginalChangeID string                          `json:"original_change_id"`
	Revision         int64                           `json:"revision"`
	Currency         string                          `json:"currency"`
	NetAmountMinor   int64                           `json:"net_amount_minor"`
	Lines            []adcashevidence.GeographicLine `json:"lines"`
	RecordedAt       time.Time                       `json:"recorded_at"`
}

type Service struct {
	pool        *pgxpool.Pool
	reader      adcashevidence.GeographyReader
	authorityID string
}

func NewService(pool *pgxpool.Pool, reader adcashevidence.GeographyReader, authorityID string) (*Service, error) {
	if pool == nil || reader == nil || !adcashevidence.ValidReference(authorityID) {
		return nil, ErrInvalid
	}
	return &Service{pool, reader, authorityID}, nil
}
func validUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}
func (r Request) valid() bool {
	return validUUID(r.TenantID) && len(r.Country) == 2 && r.Country[0] >= 'A' && r.Country[0] <= 'Z' && r.Country[1] >= 'A' && r.Country[1] <= 'Z' &&
		adreconciliation.ValidChangeID(r.ChangeID) && adcashevidence.ValidReference(r.OriginalChangeID) && r.ChangeID != r.OriginalChangeID &&
		validUUID(r.RequestedBy) && validUUID(r.ApprovedBy) && r.RequestedBy != r.ApprovedBy &&
		adcashevidence.ValidReference(r.AuthorityID) && adcashevidence.ValidReference(r.Reference) &&
		r.ExpectedRevision >= 0 && r.ExpectedRevision < financial.MaxSafeMinor &&
		utf8.ValidString(r.Reason) && len(r.Reason) >= 8 && len(r.Reason) <= 500 && strings.TrimSpace(r.Reason) == r.Reason && !strings.ContainsRune(r.Reason, 0)
}

func (s *Service) Ready(ctx context.Context) error {
	if s == nil || s.pool == nil || s.reader == nil {
		return ErrUnavailable
	}
	return s.ready(ctx, true)
}

func (s *Service) ReadyRead(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return ErrUnavailable
	}
	if err := s.ready(ctx, false); err != nil {
		return err
	}
	var ready bool
	if err := s.pool.QueryRow(ctx, `SELECT has_table_privilege('configuration.advertising_geographic_allocation_lines','SELECT')`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return ErrForbidden
	}
	return nil
}

func (s *Service) ready(ctx context.Context, write bool) error {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT current_user='planext4u_admin_runtime'
 AND has_table_privilege('configuration.advertising_geographic_allocations','SELECT')
 AND (NOT $1 OR has_table_privilege('configuration.advertising_geographic_allocations','INSERT'))
 AND NOT has_table_privilege('configuration.advertising_geographic_allocations','UPDATE,DELETE,TRUNCATE,TRIGGER')
 AND NOT has_any_column_privilege('configuration.advertising_geographic_allocations','UPDATE')
 AND has_table_privilege('configuration.advertising_geographic_status','SELECT')
 AND has_table_privilege('configuration.advertising_geographic_revenue_sources','SELECT')
 AND has_table_privilege('configuration.advertising_accounting_receipts','SELECT')
 AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.advertising_cash_netting_facts(uuid,text,text)'),'EXECUTE'),false)
 AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.advertising_recovery_facts(uuid,text,text)'),'EXECUTE'),false)
 AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.advertising_zero_cash_source(text)'),'EXECUTE'),false)
 AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.advertising_split_credit_source(text)'),'EXECUTE'),false)
 AND configuration.advertising_split_credit_geography_ready()
 AND configuration.advertising_split_credit_debits_ready()
 AND EXISTS(SELECT FROM pg_constraint WHERE conrelid='configuration.advertising_geographic_roots'::regclass
  AND contype='f' AND confrelid='configuration.advertising_cash_change_claims'::regclass AND condeferrable AND condeferred)
 AND NOT has_any_column_privilege('configuration.advertising_geographic_roots','SELECT,INSERT,UPDATE,REFERENCES')
 AND NOT has_any_column_privilege('configuration.advertising_geographic_heads','SELECT,INSERT,UPDATE,REFERENCES')
 AND NOT has_any_column_privilege('configuration.advertising_geographic_line_identities','SELECT,INSERT,UPDATE,REFERENCES')
 AND NOT has_table_privilege('configuration.advertising_geographic_roots','DELETE,TRUNCATE,TRIGGER,MAINTAIN')
 AND NOT has_table_privilege('configuration.advertising_geographic_heads','DELETE,TRUNCATE,TRIGGER,MAINTAIN')
 AND NOT has_table_privilege('configuration.advertising_geographic_line_identities','DELETE,TRUNCATE,TRIGGER,MAINTAIN')
 AND (SELECT count(*)=4 FROM pg_catalog.pg_trigger WHERE tgenabled IN('O','A') AND NOT tgisinternal AND
  (tgrelid='configuration.advertising_geographic_allocations'::regclass AND (
    tgname='advertising_geographic_allocation_validate' AND tgtype=7 AND tgfoid=to_regprocedure('configuration.validate_advertising_geographic_allocation()') OR
    tgname='advertising_geographic_allocation_publish' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.publish_advertising_geographic_allocation()')) OR
   tgrelid='configuration.advertising_cash_receipts'::regclass AND tgname='advertising_cash_geographic_credit_fence' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.fence_advertising_geographic_cash()') OR
   tgrelid='configuration.advertising_cash_adjustments'::regclass AND tgname='advertising_cash_geographic_debit_fence' AND tgtype=7 AND tgfoid=to_regprocedure('configuration.fence_advertising_geographic_cash()')))`, write).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrForbidden
	}
	return feeTaxReady(ctx, s.pool)
}

func requestFingerprint(r Request) string {
	data, _ := json.Marshal([]any{"advertising-geographic-revenue-v1", r.TenantID, r.Country, r.ChangeID, r.OriginalChangeID,
		r.RequestedBy, r.ApprovedBy, r.Reason, r.AuthorityID, r.Reference, r.ExpectedRevision})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
func find(ctx context.Context, tx pgx.Tx, r Request, fingerprint string) (Receipt, bool, error) {
	var result Receipt
	var saved string
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT change_id,original_change_id,revision,claims,recorded_at,request_sha256
 FROM configuration.advertising_geographic_allocations WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`, r.ChangeID, r.TenantID, r.Country).Scan(
		&result.ChangeID, &result.OriginalChangeID, &result.Revision, &raw, &result.RecordedAt, &saved)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, false, nil
	}
	if err != nil {
		return result, false, err
	}
	if saved != fingerprint {
		return Receipt{}, false, ErrConflict
	}
	var claims adcashevidence.GeographicClaims
	if json.Unmarshal(raw, &claims) != nil {
		return Receipt{}, false, ErrEvidence
	}
	result.Currency, result.NetAmountMinor, result.Lines = claims.Currency, claims.NetAmountMinor, claims.Lines
	return result, true, nil
}
func (s *Service) preflight(ctx context.Context, r Request, fingerprint string, guard Guard) (Receipt, bool, adcashevidence.Scope, error) {
	var scope adcashevidence.Scope
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Receipt{}, false, scope, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return Receipt{}, false, scope, err
	}
	if err = feeTaxReady(ctx, tx); err != nil {
		return Receipt{}, false, scope, err
	}
	if err = feeTaxHistoryHealthy(ctx, tx, r); err != nil {
		return Receipt{}, false, scope, err
	}
	receipt, found, err := find(ctx, tx, r, fingerprint)
	if found || err != nil {
		return receipt, found, scope, err
	}
	var revision int64
	err = tx.QueryRow(ctx, `SELECT r.tenant_id::text,r.country_code,r.provider,r.publisher_id,r.settlement_account_id,s.revision
 FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_geographic_status s ON s.original_change_id=r.change_id
 WHERE r.change_id=$1 AND r.tenant_id=$2 AND r.country_code=$3`, r.OriginalChangeID, r.TenantID, r.Country).Scan(
		&scope.TenantID, &scope.CountryCode, &scope.Provider, &scope.PublisherID, &scope.SettlementAccountID, &revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return Receipt{}, false, scope, ErrEvidence
	}
	if err != nil {
		return Receipt{}, false, scope, err
	}
	if revision != r.ExpectedRevision {
		return Receipt{}, false, scope, ErrConflict
	}
	return Receipt{}, false, scope, nil
}

// Apply performs remote verification after releasing preflight's connection.
// A current guard, the allocation and the caller's approval/audit finalization
// commit together. Exact retry recovers the original receipt during an outage.
func (s *Service) Apply(ctx context.Context, r Request, guard, finalize Guard) (Receipt, error) {
	if guard == nil || finalize == nil {
		return Receipt{}, ErrForbidden
	}
	if !r.valid() {
		return Receipt{}, ErrInvalid
	}
	if s == nil || s.pool == nil || s.reader == nil {
		return Receipt{}, ErrUnavailable
	}
	if r.AuthorityID != s.authorityID {
		return Receipt{}, ErrForbidden
	}
	fingerprint := requestFingerprint(r)
	existing, found, scope, err := s.preflight(ctx, r, fingerprint, guard)
	if found || err != nil {
		return existing, err
	}
	proof, err := s.reader.ReadGeographicAllocation(ctx, adcashevidence.Lookup{Scope: scope, Reference: r.Reference})
	if err != nil {
		if errors.Is(err, adcashevidence.ErrDenied) || errors.Is(err, adcashevidence.ErrNotFound) {
			return Receipt{}, ErrEvidence
		}
		return Receipt{}, ErrUnavailable
	}
	expected, err := adcashevidence.GeographicFingerprint(proof.GeographicClaims)
	if err != nil || !proof.ValidFor(adcashevidence.Lookup{Scope: scope, Reference: r.Reference}) || proof.AuthorityID != r.AuthorityID || proof.EvidenceSHA256 != expected {
		return Receipt{}, ErrEvidence
	}
	raw, err := json.Marshal(proof.CanonicalClaims())
	if err != nil {
		return Receipt{}, ErrEvidence
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Receipt{}, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return Receipt{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('advertising-netting-geography-v1',0))`); err != nil {
		return Receipt{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "franchise:"+r.TenantID+":"+r.Country); err != nil {
		return Receipt{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return Receipt{}, err
	}
	if err = feeTaxReady(ctx, tx); err != nil {
		return Receipt{}, err
	}
	if err = feeTaxHistoryHealthy(ctx, tx, r); err != nil {
		return Receipt{}, err
	}
	existing, found, err = find(ctx, tx, r, fingerprint)
	if found || err != nil {
		return existing, err
	}
	var at time.Time
	err = tx.QueryRow(ctx, `INSERT INTO configuration.advertising_geographic_allocations
 (change_id,original_change_id,tenant_id,country_code,revision,requested_by,approved_by,request_sha256,authority_id,reference,evidence_sha256,claims)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING recorded_at`, r.ChangeID, r.OriginalChangeID, r.TenantID, r.Country, r.ExpectedRevision+1,
		r.RequestedBy, r.ApprovedBy, fingerprint, r.AuthorityID, r.Reference, proof.EvidenceSHA256, raw).Scan(&at)
	if err != nil {
		var p *pgconn.PgError
		if errors.As(err, &p) {
			if p.Code == "23505" || p.ConstraintName == "advertising_geographic_revision" {
				return Receipt{}, ErrConflict
			}
			if p.Code == "23514" {
				return Receipt{}, ErrEvidence
			}
		}
		return Receipt{}, err
	}
	if err = finalize(ctx, tx); err != nil {
		return Receipt{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return Receipt{}, err
	}
	if err = feeTaxReady(ctx, tx); err != nil {
		return Receipt{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Receipt{}, err
	}
	return Receipt{ChangeID: r.ChangeID, OriginalChangeID: r.OriginalChangeID, Revision: r.ExpectedRevision + 1, Currency: proof.Currency,
		NetAmountMinor: proof.NetAmountMinor, Lines: proof.CanonicalClaims().Lines, RecordedAt: at}, nil
}
