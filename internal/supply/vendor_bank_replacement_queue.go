package supply

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
)

const (
	VendorBankReplacementQueueDefault = 25
	VendorBankReplacementQueueMax     = 50
)

type VendorBankReplacementReviewPage struct {
	Items      []VendorBankReplacementReview `json:"items"`
	NextCursor string                        `json:"next_cursor,omitempty"`
}

// ListPending reads only the masked owner projection. The live read guard
// runs in the same transaction and holds its policy locks through the query.
func (s *VendorBankReplacementService) ListPending(ctx context.Context, tenant, country, cursor string, limit int,
	authorize func(context.Context, pgx.Tx) error,
) (VendorBankReplacementReviewPage, error) {
	if authorize == nil {
		return VendorBankReplacementReviewPage{}, ErrForbidden
	}
	if country != "IN" || !validVendorBankUUID(tenant) || (cursor != "" && !validVendorBankUUID(cursor)) ||
		limit < 1 || limit > VendorBankReplacementQueueMax {
		return VendorBankReplacementReviewPage{}, ErrInvalidRequest
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return VendorBankReplacementReviewPage{}, err
	}
	defer tx.Rollback(ctx)
	if err = authorize(ctx, tx); err != nil {
		return VendorBankReplacementReviewPage{}, err
	}
	var raw []byte
	if err = tx.QueryRow(ctx, `SELECT supply.pending_vendor_bank_replacements($1,$2,NULLIF($3,'')::uuid,$4)`,
		tenant, country, cursor, limit+1).Scan(&raw); err != nil {
		return VendorBankReplacementReviewPage{}, err
	}
	if len(raw) == 0 {
		return VendorBankReplacementReviewPage{}, ErrInvalidRequest
	}
	var page VendorBankReplacementReviewPage
	if err = json.Unmarshal(raw, &page.Items); err != nil {
		return VendorBankReplacementReviewPage{}, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor = page.Items[limit-1].ID
	}
	if err = tx.Commit(ctx); err != nil {
		return VendorBankReplacementReviewPage{}, err
	}
	return page, nil
}
