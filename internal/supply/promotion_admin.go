package supply

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// ValidPromotionReviewDecision accepts a controlled code so reviewer notes
// and administrative identities do not enter the vendor response.
func ValidPromotionReviewDecision(approve bool, code string) bool {
	if approve {
		return code == PromotionPlanningApproved
	}
	switch code {
	case "NEEDS_CHANGES", "POLICY_CONCERN", "INELIGIBLE_TERMS":
		return true
	default:
		return false
	}
}

func (service *PostgresService) ListPendingPromotionReviews(ctx context.Context, tenant, country, after string, limit int) (PromotionPage, error) {
	if !postgresSupplyUUID(tenant) || !validPromotionPage(after, limit) {
		return PromotionPage{}, ErrInvalidRequest
	}
	rows, err := service.pool.Query(ctx, `SELECT `+promotionColumns+` FROM supply.promotions
		WHERE tenant_id=$1 AND country=$2 AND status='PENDING_REVIEW'
		AND (NULLIF($3,'') IS NULL OR id>NULLIF($3,'')::uuid) ORDER BY id LIMIT $4`, tenant, country, after, limit+1)
	if err != nil {
		return PromotionPage{}, err
	}
	return scanPromotionPage(rows, limit)
}

type PromotionReviewDecision struct {
	Tenant, Country, PromotionID, Requester, Approver string
	Revision                                          int64
	Approve                                           bool
	Code                                              string
}

// ReviewPromotion records a planning decision in the same transaction as the
// independent administrative approval. The guard uses this transaction to
// check both reviewers and fresh MFA after all preceding lock waits.
func (service *PostgresService) ReviewPromotion(ctx context.Context, d PromotionReviewDecision,
	guard, finalize func(context.Context, pgx.Tx) error) error {
	if !postgresSupplyUUID(d.Tenant) || !postgresSupplyUUID(d.PromotionID) ||
		!postgresSupplyUUID(d.Requester) || !postgresSupplyUUID(d.Approver) ||
		d.Requester == d.Approver || d.Revision != 2 || !ValidPromotionReviewDecision(d.Approve, d.Code) ||
		guard == nil || finalize == nil {
		return ErrInvalidRequest
	}
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockPromotionAuthority(ctx, tx, d.Tenant); err != nil {
		return err
	}
	candidate, err := scanPromotion(tx.QueryRow(ctx, `SELECT `+promotionColumns+` FROM supply.promotions
		WHERE tenant_id=$1 AND country=$2 AND id=$3`, d.Tenant, d.Country, d.PromotionID))
	if err != nil {
		return err
	}
	if candidate.VendorID == d.Requester || candidate.VendorID == d.Approver {
		return ErrForbidden
	}
	owner := Actor{TenantID: d.Tenant, Country: d.Country, Subject: candidate.VendorID}
	if err = lockApprovedPromotionVendor(ctx, tx, owner); err != nil {
		return err
	}
	current, err := scanPromotion(tx.QueryRow(ctx, `SELECT `+promotionColumns+` FROM supply.promotions
		WHERE tenant_id=$1 AND country=$2 AND id=$3 AND vendor_identity_id=$4 FOR UPDATE`,
		d.Tenant, d.Country, d.PromotionID, owner.Subject))
	if err != nil {
		return err
	}
	if current.Status != PromotionPendingReview || current.Revision != d.Revision {
		return ErrConflict
	}
	if err = guard(ctx, tx); err != nil {
		return err
	}
	if err = requirePromotionActivity(ctx, tx, owner); err != nil {
		return err
	}
	status := PromotionReviewRejected
	if d.Approve {
		status = PromotionReviewApproved
	}
	tag, err := tx.Exec(ctx, `UPDATE supply.promotions
		SET status=$1,revision=revision+1,reviewed_at=clock_timestamp(),review_reason_code=$2
		WHERE tenant_id=$3 AND country=$4 AND id=$5 AND revision=$6 AND status='PENDING_REVIEW'`,
		status, d.Code, d.Tenant, d.Country, d.PromotionID, d.Revision)
	if err != nil {
		return mapSupplyError(err)
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	if err = finalize(ctx, tx); err != nil {
		return err
	}
	if err = guard(ctx, tx); err != nil {
		return err
	}
	if err = requirePromotionActivity(ctx, tx, owner); err != nil {
		return err
	}
	return mapSupplyError(tx.Commit(ctx))
}
