package fulfillment

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"regexp"
)

type PayoutPage struct {
	Items              []Payout `json:"items"`
	NextCursor         string   `json:"next_cursor,omitempty"`
	ProviderConfigured bool     `json:"provider_configured"`
}

func (s *PostgresService) GetPayout(ctx context.Context, tenant, country, id string) (Payout, error) {
	if !fulfillmentIsUUID(tenant) || !regexp.MustCompile(`^[A-Z]{2}$`).MatchString(country) || !fulfillmentIsUUID(id) {
		return Payout{}, ErrInvalidRequest
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Payout{}, err
	}
	defer tx.Rollback(ctx)
	j, err := readPayoutJob(ctx, tx, tenant, country, id, false)
	if errors.Is(err, ErrPayoutAuthority) {
		p, e := loadPostgresPayout(ctx, tx, tenant, country, id, false)
		if e != nil {
			return p, e
		}
		p.Status = PayoutReview
		p.RequiresReconciliation = true
		return p, tx.Commit(ctx)
	}
	if err != nil {
		return Payout{}, err
	}
	return j.Payout, tx.Commit(ctx)
}
func (s *PostgresService) PayoutWorkspace(ctx context.Context, tenant, country, cursor string, limit int) (PayoutPage, error) {
	page := PayoutPage{Items: []Payout{}, ProviderConfigured: s.PayoutProviderConfigured()}
	if !fulfillmentIsUUID(tenant) || !regexp.MustCompile(`^[A-Z]{2}$`).MatchString(country) || cursor != "" && !fulfillmentIsUUID(cursor) || limit < 1 || limit > 500 {
		return page, ErrInvalidRequest
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return page, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT id::text FROM fulfillment.payouts WHERE tenant_id=$1 AND country=$2 AND($3='' OR id>NULLIF($3,'')::uuid) ORDER BY id LIMIT $4`, tenant, country, cursor, limit+1)
	if err != nil {
		return page, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return page, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return page, err
	}
	if len(ids) > limit {
		ids = ids[:limit]
		page.NextCursor = ids[limit-1]
	}
	for _, id := range ids {
		j, e := readPayoutJob(ctx, tx, tenant, country, id, false)
		if errors.Is(e, ErrPayoutAuthority) {
			p, loadErr := loadPostgresPayout(ctx, tx, tenant, country, id, false)
			if loadErr != nil {
				return page, loadErr
			}
			p.Status = PayoutReview
			p.RequiresReconciliation = true
			page.Items = append(page.Items, p)
			continue
		}
		if e != nil {
			return page, e
		}
		page.Items = append(page.Items, j.Payout)
	}
	return page, tx.Commit(ctx)
}
