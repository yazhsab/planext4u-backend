package adminops

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adgeography"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

var (
	ErrAdGeographyEvidence = errors.New("geographic revenue does not match current independently verified cash")
	ErrAdGeographyConflict = errors.New("geographic allocation revision or evidence changed")
)

func adGeographyTerms(c Command, bound bool) (string, int64, bool) {
	want := 2
	if bound {
		want++
	}
	if !IsAdCashReconciliation(c) || c.Action != ActionAttributeAdGeography || len(c.Payload) != want || !adreconciliation.ValidChangeID(c.TargetID) {
		return "", 0, false
	}
	ref, ok := c.Payload["allocation_reference"].(string)
	if !ok || !adcashevidence.ValidReference(ref) {
		return "", 0, false
	}
	raw, err := json.Marshal(c.Payload["expected_revision"])
	if err != nil {
		return "", 0, false
	}
	var revision int64
	if json.Unmarshal(raw, &revision) != nil || string(raw) == "null" || revision < 0 || revision >= financial.MaxSafeMinor {
		return "", 0, false
	}
	return ref, revision, true
}

func (e *AdvertisingCashExecutor) executeGeographicApproval(p Principal, c Change, binding AdvertisingCashBinding, finalize func(context.Context, pgx.Tx) error) error {
	if e.geography == nil || binding.GeographicAuthorityID == "" {
		return ErrForbidden
	}
	ref, revision, ok := adGeographyTerms(c.Command, true)
	if !ok {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
	defer cancel()
	guard := func(ctx context.Context, tx pgx.Tx) error {
		if err := e.policy.AuthorizeAdCashMutation(ctx, tx, p, c); err != nil {
			return err
		}
		var matches bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.advertising_accounting_receipts WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3 AND provider=$4 AND publisher_id=$5 AND settlement_account_id=$6 AND publisher_authority_id=$7 AND account_authority_id=$8)`, c.Command.TargetID, p.TenantID, p.Country, binding.Scope.Provider, binding.Scope.PublisherID, binding.Scope.SettlementAccountID, binding.RemittanceAuthorityID, binding.BankAuthorityID).Scan(&matches)
		if err != nil {
			return err
		}
		if !matches {
			return ErrForbidden
		}
		return nil
	}
	_, err := e.geography.Apply(ctx, adgeography.Request{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, OriginalChangeID: c.Command.TargetID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason, AuthorityID: binding.GeographicAuthorityID, Reference: ref, ExpectedRevision: revision}, guard, finalize)
	switch {
	case errors.Is(err, adgeography.ErrInvalid):
		return ErrInvalidRequest
	case errors.Is(err, adgeography.ErrForbidden):
		return ErrForbidden
	case errors.Is(err, adgeography.ErrEvidence):
		return ErrAdGeographyEvidence
	case errors.Is(err, adgeography.ErrConflict):
		return ErrAdGeographyConflict
	case err == nil, errors.Is(err, ErrRevisionConflict), errors.Is(err, ErrForbidden), errors.Is(err, ErrFreshMFARequired):
		return err
	default:
		return ErrExecutionFailed
	}
}
