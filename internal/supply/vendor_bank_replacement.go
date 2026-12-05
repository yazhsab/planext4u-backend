package supply

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrVendorBankReplacementBlocked  = errors.New("vendor bank replacement is blocked by unresolved payouts")
	ErrVendorBankReplacementEvidence = errors.New("vendor bank replacement requires the same recently verified bank destination")
	vendorBankReferencePattern       = regexp.MustCompile(`^bankref_[a-f0-9]{32}$`)
	vendorBankChangePattern          = regexp.MustCompile(`^change-[a-f0-9]{64}$`)
)

type VendorBankReplacementScope struct {
	TenantID string
	Country  string
	VendorID string
}

type VendorBankReplacementInput struct {
	ExpectedApplicationRevision int64  `json:"expected_application_revision"`
	ReplacementBankReference    string `json:"replacement_bank_reference"`
}

type VendorBankReplacementProposal struct {
	ID                          string    `json:"id"`
	VerificationSessionID       string    `json:"verification_session_id"`
	ExpectedApplicationRevision int64     `json:"expected_application_revision"`
	Status                      string    `json:"status"`
	CandidateLast4              string    `json:"candidate_last4"`
	CreatedAt                   time.Time `json:"created_at"`
	UpdatedAt                   time.Time `json:"updated_at"`
	AppliedApplicationRevision  int64     `json:"applied_application_revision,omitempty"`
}

type VendorBankReplacementReview struct {
	VendorBankReplacementProposal
	VendorID                   string `json:"vendor_id"`
	CurrentLast4               string `json:"current_last4,omitempty"`
	CurrentApplicationRevision int64  `json:"current_application_revision"`
}

type VendorBankReplacementRequest struct {
	TenantID                    string
	Country                     string
	VendorID                    string
	ChangeID                    string
	RequestedBy                 string
	ApprovedBy                  string
	ProposalID                  string
	ExpectedApplicationRevision int64
}

type VendorBankReplacementService struct {
	pool *pgxpool.Pool
}

func NewVendorBankReplacementService(pool *pgxpool.Pool) (*VendorBankReplacementService, error) {
	if pool == nil {
		return nil, ErrInvalidRequest
	}
	return &VendorBankReplacementService{pool: pool}, nil
}

// Ready verifies the caller has the appropriate narrow owner interface and
// cannot directly read or mutate replacement requests.
func (s *VendorBankReplacementService) Ready(ctx context.Context) error {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT
		NOT has_table_privilege(current_user,'supply.vendor_bank_replacement_requests','SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
		AND (
			(has_function_privilege(current_user,'supply.read_vendor_bank_replacement(uuid,text,uuid,uuid)','EXECUTE')
			AND has_function_privilege(current_user,'supply.submit_vendor_bank_replacement(uuid,text,uuid,uuid,bigint,text)','EXECUTE')
			AND has_function_privilege(current_user,'supply.cancel_vendor_bank_replacement(uuid,text,uuid,uuid)','EXECUTE'))
			OR (has_function_privilege(current_user,'supply.vendor_bank_replacement_review(uuid,text,uuid)','EXECUTE')
			AND COALESCE(has_function_privilege(current_user,to_regprocedure('supply.pending_vendor_bank_replacements(uuid,text,uuid,integer)')::oid,'EXECUTE'),false)
			AND has_function_privilege(current_user,'supply.approve_vendor_bank_replacement(uuid,text,uuid,text,uuid,uuid,bigint,uuid)','EXECUTE'))
		)`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrForbidden
	}
	return nil
}

func (s *VendorBankReplacementService) Submit(ctx context.Context, scope VendorBankReplacementScope, key string, input VendorBankReplacementInput) (VendorBankReplacementProposal, error) {
	if !scope.valid() || !validKey(key) || !validVendorBankRevision(input.ExpectedApplicationRevision) ||
		!vendorBankReferencePattern.MatchString(input.ReplacementBankReference) {
		return VendorBankReplacementProposal{}, ErrInvalidRequest
	}
	proposal := uuid.NewSHA1(uuid.NameSpaceOID, []byte("vendor-bank-replacement:"+scope.TenantID+":"+scope.Country+":"+scope.VendorID+":"+key)).String()
	return s.mutateOwner(ctx, scope, proposal, `SELECT supply.submit_vendor_bank_replacement($1,$2,$3,$4,$5,$6)`,
		scope.TenantID, scope.Country, scope.VendorID, proposal, input.ExpectedApplicationRevision, input.ReplacementBankReference)
}

func (s *VendorBankReplacementService) Current(ctx context.Context, scope VendorBankReplacementScope) (VendorBankReplacementProposal, error) {
	if !scope.valid() {
		return VendorBankReplacementProposal{}, ErrInvalidRequest
	}
	return readVendorBankReplacement(ctx, s.pool, scope, nil)
}

func (s *VendorBankReplacementService) Cancel(ctx context.Context, scope VendorBankReplacementScope, proposal string) (VendorBankReplacementProposal, error) {
	if !scope.valid() || !validVendorBankUUID(proposal) {
		return VendorBankReplacementProposal{}, ErrInvalidRequest
	}
	return s.mutateOwner(ctx, scope, proposal, `SELECT supply.cancel_vendor_bank_replacement($1,$2,$3,$4)`,
		scope.TenantID, scope.Country, scope.VendorID, proposal)
}

func (s *VendorBankReplacementService) Review(ctx context.Context, tenant, country, proposal string) (VendorBankReplacementReview, error) {
	if country != "IN" || !validVendorBankUUID(tenant) || !validVendorBankUUID(proposal) {
		return VendorBankReplacementReview{}, ErrInvalidRequest
	}
	return reviewVendorBankReplacement(ctx, s.pool, tenant, country, proposal)
}

// Apply finalizes the exact independently authorized admin command and applies
// its vendor proposal in one transaction. Owner SQL verifies the written audit
// evidence and holds the same fences as payout claims and external dispatch.
func (s *VendorBankReplacementService) Apply(ctx context.Context, request VendorBankReplacementRequest,
	authorize, finalize func(context.Context, pgx.Tx) error,
) (VendorBankReplacementProposal, error) {
	scope := VendorBankReplacementScope{TenantID: request.TenantID, Country: request.Country, VendorID: request.VendorID}
	if !scope.valid() || !validVendorBankUUID(request.ProposalID) || !vendorBankChangePattern.MatchString(request.ChangeID) ||
		!validVendorBankUUID(request.RequestedBy) || !validVendorBankUUID(request.ApprovedBy) ||
		!validVendorBankRevision(request.ExpectedApplicationRevision) {
		return VendorBankReplacementProposal{}, ErrInvalidRequest
	}
	if authorize == nil || finalize == nil || request.RequestedBy == request.ApprovedBy ||
		request.RequestedBy == request.VendorID || request.ApprovedBy == request.VendorID {
		return VendorBankReplacementProposal{}, ErrForbidden
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return VendorBankReplacementProposal{}, err
	}
	defer tx.Rollback(ctx)
	if err = authorize(ctx, tx); err != nil {
		return VendorBankReplacementProposal{}, err
	}
	review, err := reviewVendorBankReplacement(ctx, tx, scope.TenantID, scope.Country, request.ProposalID)
	if err != nil {
		return VendorBankReplacementProposal{}, err
	}
	if review.VendorID != scope.VendorID {
		return VendorBankReplacementProposal{}, ErrNotFound
	}
	if review.ExpectedApplicationRevision != request.ExpectedApplicationRevision || review.Status == "CANCELLED" {
		return VendorBankReplacementProposal{}, ErrConflict
	}
	if review.Status == "PENDING_APPROVAL" {
		if err = finalize(ctx, tx); err != nil {
			return VendorBankReplacementProposal{}, err
		}
	}
	err = vendorBankReplacementOutcome(tx.QueryRow(ctx, `SELECT supply.approve_vendor_bank_replacement($1,$2,$3,$4,$5,$6,$7,$8)`,
		scope.TenantID, scope.Country, scope.VendorID, request.ChangeID, request.RequestedBy, request.ApprovedBy,
		request.ExpectedApplicationRevision, request.ProposalID))
	if err != nil {
		return VendorBankReplacementProposal{}, err
	}
	review, err = reviewVendorBankReplacement(ctx, tx, scope.TenantID, scope.Country, request.ProposalID)
	if err != nil {
		return VendorBankReplacementProposal{}, err
	}
	if err = authorize(ctx, tx); err != nil {
		return VendorBankReplacementProposal{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return VendorBankReplacementProposal{}, err
	}
	return review.VendorBankReplacementProposal, nil
}

func (s *VendorBankReplacementService) mutateOwner(ctx context.Context, scope VendorBankReplacementScope, proposal, query string, args ...any) (VendorBankReplacementProposal, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return VendorBankReplacementProposal{}, err
	}
	defer tx.Rollback(ctx)
	if err = vendorBankReplacementOutcome(tx.QueryRow(ctx, query, args...)); err != nil {
		return VendorBankReplacementProposal{}, err
	}
	result, err := readVendorBankReplacement(ctx, tx, scope, proposal)
	if err != nil {
		return VendorBankReplacementProposal{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return VendorBankReplacementProposal{}, err
	}
	return result, nil
}

type vendorBankReplacementQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func readVendorBankReplacement(ctx context.Context, q vendorBankReplacementQuerier, scope VendorBankReplacementScope, proposal any) (result VendorBankReplacementProposal, err error) {
	err = scanVendorBankReplacement(q.QueryRow(ctx, `SELECT supply.read_vendor_bank_replacement($1,$2,$3,$4)`,
		scope.TenantID, scope.Country, scope.VendorID, proposal), &result)
	return result, err
}

func reviewVendorBankReplacement(ctx context.Context, q vendorBankReplacementQuerier, tenant, country, proposal string) (result VendorBankReplacementReview, err error) {
	err = scanVendorBankReplacement(q.QueryRow(ctx, `SELECT supply.vendor_bank_replacement_review($1,$2,$3)`, tenant, country, proposal), &result)
	return result, err
}

func scanVendorBankReplacement(row pgx.Row, result any) error {
	var raw []byte
	if err := row.Scan(&raw); err != nil {
		return err
	}
	if len(raw) == 0 {
		return ErrNotFound
	}
	return json.Unmarshal(raw, result)
}

func vendorBankReplacementOutcome(row pgx.Row) error {
	var status string
	if err := row.Scan(&status); err != nil {
		return err
	}
	switch status {
	case "OK":
		return nil
	case "INVALID":
		return ErrInvalidRequest
	case "NOT_FOUND":
		return ErrNotFound
	case "FORBIDDEN":
		return ErrForbidden
	case "CONFLICT":
		return ErrConflict
	case "BLOCKED":
		return ErrVendorBankReplacementBlocked
	case "EVIDENCE":
		return ErrVendorBankReplacementEvidence
	default:
		return errors.New("unexpected vendor bank replacement result")
	}
}

func (scope VendorBankReplacementScope) valid() bool {
	return scope.Country == "IN" && validVendorBankUUID(scope.TenantID) && validVendorBankUUID(scope.VendorID)
}

func validVendorBankUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func validVendorBankRevision(revision int64) bool {
	return revision > 0 && revision < math.MaxInt64
}
