package adminops

import (
	"context"
	"encoding/json"
	"errors"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

const ActionReplaceVendorBank = "REPLACE_VENDOR_BANK_DESTINATION"

func IsVendorBankReplacement(c Command) bool {
	return c.Domain == DomainPolicy && c.Action == ActionReplaceVendorBank
}

type VendorBankReplacementAuthorizer interface {
	AuthorizeVendorBankReplacement(context.Context, pgx.Tx, Principal, Change) error
}

type vendorBankReplacementExecutor struct {
	owner  *supply.VendorBankReplacementService
	policy VendorBankReplacementAuthorizer
}

// EnableVendorBankReplacement is called during startup after database readiness.
func (s *PostgresService) EnableVendorBankReplacement(owner *supply.VendorBankReplacementService, policy VendorBankReplacementAuthorizer) error {
	if owner == nil || policy == nil || s.vendorBankReplacement != nil {
		return ErrInvalidRequest
	}
	s.vendorBankReplacement = &vendorBankReplacementExecutor{owner: owner, policy: policy}
	return nil
}

func vendorBankReplacementTerms(c Command) (proposal string, revision int64, err error) {
	if !IsVendorBankReplacement(c) || !canonicalUUID(c.TargetID) || c.TargetID == uuid.Nil.String() || len(c.Payload) != 2 {
		return "", 0, ErrInvalidRequest
	}
	proposal, _ = c.Payload["proposal_id"].(string)
	value, marshalErr := json.Marshal(c.Payload["expected_application_revision"])
	if !canonicalUUID(proposal) || proposal == uuid.Nil.String() || marshalErr != nil || json.Unmarshal(value, &revision) != nil || revision < 1 || revision == math.MaxInt64 {
		return "", 0, ErrInvalidRequest
	}
	return proposal, revision, nil
}

func (e *vendorBankReplacementExecutor) validateProposal(ctx context.Context, p Principal, c Command) error {
	proposal, revision, err := vendorBankReplacementTerms(c)
	if err != nil {
		return err
	}
	if p.Country != "IN" || p.SubjectID == c.TargetID {
		return ErrForbidden
	}
	review, err := e.owner.Review(ctx, p.TenantID, p.Country, proposal)
	if err != nil {
		return vendorBankReplacementError(err)
	}
	if review.VendorID != c.TargetID {
		return ErrChangeNotFound
	}
	if review.ExpectedApplicationRevision != revision || review.CurrentApplicationRevision != revision || review.Status != "PENDING_APPROVAL" {
		return ErrRevisionConflict
	}
	return nil
}

func (e *vendorBankReplacementExecutor) approve(ctx context.Context, p Principal, c Change, finalize func(context.Context, pgx.Tx) error) error {
	proposal, revision, err := vendorBankReplacementTerms(c.Command)
	if err != nil {
		return err
	}
	if p.Country != "IN" || p.TenantID != c.TenantID || p.Country != c.Country ||
		p.SubjectID == c.RequestedBy || p.SubjectID == c.Command.TargetID || c.RequestedBy == c.Command.TargetID {
		return ErrForbidden
	}
	_, err = e.owner.Apply(ctx, supply.VendorBankReplacementRequest{
		TenantID: p.TenantID, Country: p.Country, VendorID: c.Command.TargetID,
		ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID,
		ProposalID: proposal, ExpectedApplicationRevision: revision,
	}, func(ctx context.Context, tx pgx.Tx) error {
		return e.policy.AuthorizeVendorBankReplacement(ctx, tx, p, c)
	}, finalize)
	return vendorBankReplacementError(err)
}

var (
	ErrVendorBankPendingPayout = errors.New("a payout is still unresolved")
	ErrVendorBankFreshEvidence = errors.New("the vendor must refresh the replacement verification")
)

func vendorBankReplacementError(err error) error {
	switch {
	case err == nil, errors.Is(err, ErrForbidden), errors.Is(err, ErrFreshMFARequired), errors.Is(err, ErrRevisionConflict):
		return err
	case errors.Is(err, supply.ErrForbidden):
		return ErrForbidden
	case errors.Is(err, supply.ErrInvalidRequest):
		return ErrInvalidRequest
	case errors.Is(err, supply.ErrNotFound):
		return ErrChangeNotFound
	case errors.Is(err, supply.ErrConflict):
		return ErrRevisionConflict
	case errors.Is(err, supply.ErrVendorBankReplacementBlocked):
		return ErrVendorBankPendingPayout
	case errors.Is(err, supply.ErrVendorBankReplacementEvidence):
		return ErrVendorBankFreshEvidence
	default:
		return ErrExecutionFailed
	}
}
