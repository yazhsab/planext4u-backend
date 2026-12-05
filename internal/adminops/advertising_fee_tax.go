package adminops

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
)

func adFeeTaxTerms(c Command, bound bool) (string, string, int64, bool) {
	want := 3
	if bound {
		want++
	}
	if c.Domain != DomainPolicy || c.Action != ActionReconcileAdFeeTax || !adreconciliation.ValidChangeID(c.TargetID) || len(c.Payload) != want {
		return "", "", 0, false
	}
	p, _ := c.Payload["statement_reference"].(string)
	a, _ := c.Payload["account_confirmation_reference"].(string)
	if !adcashevidence.ValidReference(p) || !adcashevidence.ValidReference(a) {
		return "", "", 0, false
	}
	raw, err := json.Marshal(c.Payload["expected_revision"])
	if err != nil || string(raw) == "null" {
		return "", "", 0, false
	}
	var revision int64
	if json.Unmarshal(raw, &revision) != nil || revision < 0 || revision >= 10000 {
		return "", "", 0, false
	}
	return p, a, revision, true
}

func (e *AdvertisingCashExecutor) executeFeeTaxApproval(p Principal, c Change, b AdvertisingCashBinding, finalize func(context.Context, pgx.Tx) error) error {
	publisher, account, revision, ok := adFeeTaxTerms(c.Command, true)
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
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM configuration.advertising_accounting_receipts WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3 AND provider=$4 AND publisher_id=$5 AND settlement_account_id=$6 AND publisher_authority_id=$7 AND account_authority_id=$8)`, c.Command.TargetID, p.TenantID, p.Country, b.Scope.Provider, b.Scope.PublisherID, b.Scope.SettlementAccountID, b.RemittanceAuthorityID, b.BankAuthorityID).Scan(&matches); err != nil {
			return err
		}
		if !matches {
			return ErrForbidden
		}
		return nil
	}
	_, err := e.service.ApplyFeeTax(ctx, adreconciliation.FeeTaxRequest{ChangeID: c.ID, OriginalChangeID: c.Command.TargetID, TenantID: p.TenantID, CountryCode: p.Country, Provider: b.Scope.Provider, PublisherID: b.Scope.PublisherID, SettlementAccountID: b.Scope.SettlementAccountID,
		StatementReference: publisher, ConfirmationReference: account, ExpectedRevision: revision, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, guard, finalize)
	switch {
	case errors.Is(err, adreconciliation.ErrInvalid):
		return ErrInvalidRequest
	case errors.Is(err, adreconciliation.ErrForbidden):
		return ErrForbidden
	case errors.Is(err, adreconciliation.ErrEvidence):
		return ErrAdCashEvidence
	case errors.Is(err, adreconciliation.ErrConflict):
		return ErrAdCashConflict
	case err == nil, errors.Is(err, ErrRevisionConflict), errors.Is(err, ErrForbidden), errors.Is(err, ErrFreshMFARequired):
		return err
	default:
		return ErrExecutionFailed
	}
}
