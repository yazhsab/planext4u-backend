package supply

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
)

const (
	PromotionDraft            = "DRAFT"
	PromotionPendingReview    = "PENDING_REVIEW"
	PromotionReviewApproved   = "REVIEW_APPROVED"
	PromotionReviewRejected   = "REVIEW_REJECTED"
	PromotionPlanningApproved = "PLANNING_APPROVED"
)

type PromotionPage struct {
	Items      []Promotion `json:"items"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

const promotionColumns = `id::text,vendor_identity_id::text,title,kind,budget_minor,currency,status,starts_at,ends_at,
	impressions,conversions,revision,submitted_at,reviewed_at,COALESCE(review_reason_code,'')`

type promotionScanner interface{ Scan(...any) error }

func scanPromotion(row promotionScanner) (Promotion, error) {
	var v Promotion
	err := row.Scan(&v.ID, &v.VendorID, &v.Title, &v.Kind, &v.Budget.AmountMinor, &v.Budget.Currency, &v.Status, &v.StartsAt, &v.EndsAt,
		&v.Impressions, &v.Conversions, &v.Revision, &v.SubmittedAt, &v.ReviewedAt, &v.ReviewReasonCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return Promotion{}, ErrNotFound
	}
	return v, err
}

func validPromotionPage(after string, limit int) bool {
	return limit >= 1 && limit <= 100 && (after == "" || postgresSupplyUUID(after))
}

func (service *PostgresService) PromotionReviewReady(ctx context.Context) error {
	rows, err := service.pool.Query(ctx, `SELECT `+promotionColumns+` FROM supply.promotions LIMIT 0`)
	if err != nil {
		return err
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	var allowed bool
	if err = service.pool.QueryRow(ctx, `SELECT has_function_privilege(current_user,
		'supply.lock_approved_promotion_vendor(uuid,text,uuid)', 'EXECUTE')`).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return ErrPromotionAuthorityUnavailable
	}
	return participantguard.NewActivityReady(ctx, service.pool)
}

func lockPromotionAuthority(ctx context.Context, tx pgx.Tx, tenant string) error {
	// Match the identity and commercial geography authorization lock order.
	for _, prefix := range []string{"organization:", "commercialgeo:"} {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, prefix+tenant); err != nil {
			return fmt.Errorf("%w: %v", ErrPromotionAuthorityUnavailable, err)
		}
	}
	return nil
}

func lockApprovedPromotionVendor(ctx context.Context, tx pgx.Tx, actor Actor) error {
	var approved bool
	if err := tx.QueryRow(ctx, `SELECT supply.lock_approved_promotion_vendor($1,$2,$3)`,
		actor.TenantID, actor.Country, actor.Subject).Scan(&approved); err != nil {
		return fmt.Errorf("%w: %v", ErrPromotionAuthorityUnavailable, err)
	}
	if !approved {
		return ErrForbidden
	}
	return nil
}

func (service *PostgresService) beginPromotionRead(ctx context.Context, actor Actor) (pgx.Tx, error) {
	if !postgresSupplyActor(actor) || !hasRole(actor, "VENDOR") {
		return nil, ErrForbidden
	}
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	if err = lockPromotionAuthority(ctx, tx, actor.TenantID); err == nil {
		err = lockApprovedPromotionVendor(ctx, tx, actor)
	}
	if err == nil {
		err = requirePromotionActivity(ctx, tx, actor)
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

func (service *PostgresService) ListPromotions(ctx context.Context, actor Actor, after string, limit int) (PromotionPage, error) {
	if !validPromotionPage(after, limit) {
		return PromotionPage{}, ErrInvalidRequest
	}
	tx, err := service.beginPromotionRead(ctx, actor)
	if err != nil {
		return PromotionPage{}, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT `+promotionColumns+` FROM supply.promotions
		WHERE tenant_id=$1 AND country=$2 AND vendor_identity_id=$3
		AND (NULLIF($4,'') IS NULL OR id>NULLIF($4,'')::uuid) ORDER BY id LIMIT $5`,
		actor.TenantID, actor.Country, actor.Subject, after, limit+1)
	if err != nil {
		return PromotionPage{}, err
	}
	page, err := scanPromotionPage(rows, limit)
	if err != nil {
		return PromotionPage{}, err
	}
	if err = requirePromotionActivity(ctx, tx, actor); err != nil {
		return PromotionPage{}, err
	}
	return page, tx.Commit(ctx)
}

func scanPromotionPage(rows pgx.Rows, limit int) (PromotionPage, error) {
	defer rows.Close()
	page := PromotionPage{Items: make([]Promotion, 0, limit)}
	for rows.Next() {
		if len(page.Items) == limit {
			page.NextCursor = page.Items[limit-1].ID
			break
		}
		v, err := scanPromotion(rows)
		if err != nil {
			return PromotionPage{}, err
		}
		page.Items = append(page.Items, v)
	}
	rows.Close()
	return page, rows.Err()
}

func (service *PostgresService) GetPromotion(ctx context.Context, actor Actor, id string) (Promotion, error) {
	if !postgresSupplyUUID(id) {
		return Promotion{}, ErrInvalidRequest
	}
	tx, err := service.beginPromotionRead(ctx, actor)
	if err != nil {
		return Promotion{}, err
	}
	defer tx.Rollback(ctx)
	v, err := scanPromotion(tx.QueryRow(ctx, `SELECT `+promotionColumns+` FROM supply.promotions
		WHERE tenant_id=$1 AND country=$2 AND vendor_identity_id=$3 AND id=$4`,
		actor.TenantID, actor.Country, actor.Subject, id))
	if err != nil {
		return Promotion{}, err
	}
	if err = requirePromotionActivity(ctx, tx, actor); err != nil {
		return Promotion{}, err
	}
	return v, tx.Commit(ctx)
}

func (service *PostgresService) SubmitPromotion(ctx context.Context, actor Actor, id, key string, revision int64) (Promotion, bool, error) {
	if !postgresSupplyActor(actor) || !hasRole(actor, "VENDOR") {
		return Promotion{}, false, ErrForbidden
	}
	if !postgresSupplyUUID(id) || !validKey(key) || revision < 1 {
		return Promotion{}, false, ErrInvalidRequest
	}
	const operation = "promotion:submit"
	ctx, cancel := context.WithTimeout(ctx, supplyOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Promotion{}, false, err
	}
	defer tx.Rollback(ctx)
	if err = lockPromotionAuthority(ctx, tx, actor.TenantID); err != nil {
		return Promotion{}, false, err
	}
	if err = supplyCommandLock(ctx, tx, actor, operation, key); err != nil {
		return Promotion{}, false, err
	}
	fingerprint := digest(struct {
		ID       string
		Revision int64
	}{id, revision})
	var prior Promotion
	replay, err := loadSupplyReplay(ctx, tx, actor, operation, key, fingerprint, &prior)
	if err != nil || replay {
		return prior, replay, err
	}
	if err = lockApprovedPromotionVendor(ctx, tx, actor); err != nil {
		return Promotion{}, false, err
	}
	current, err := scanPromotion(tx.QueryRow(ctx, `SELECT `+promotionColumns+` FROM supply.promotions
		WHERE tenant_id=$1 AND country=$2 AND vendor_identity_id=$3 AND id=$4 FOR UPDATE`,
		actor.TenantID, actor.Country, actor.Subject, id))
	if err != nil {
		return Promotion{}, false, err
	}
	if current.Revision != revision {
		return Promotion{}, false, ErrConflict
	}
	if current.Status != PromotionDraft {
		return Promotion{}, false, ErrInvalidTransition
	}
	if err = requirePromotionActivity(ctx, tx, actor); err != nil {
		return Promotion{}, false, err
	}
	result, err := scanPromotion(tx.QueryRow(ctx, `UPDATE supply.promotions
		SET status='PENDING_REVIEW',revision=revision+1,submitted_at=clock_timestamp()
		WHERE tenant_id=$1 AND country=$2 AND vendor_identity_id=$3 AND id=$4 RETURNING `+promotionColumns,
		actor.TenantID, actor.Country, actor.Subject, id))
	if err != nil {
		return Promotion{}, false, err
	}
	if err = storeSupplyReplay(ctx, tx, actor, operation, key, fingerprint, result, *result.SubmittedAt); err != nil {
		return Promotion{}, false, err
	}
	if err = requirePromotionActivity(ctx, tx, actor); err != nil {
		return Promotion{}, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Promotion{}, false, mapSupplyError(err)
	}
	return result, false, nil
}
