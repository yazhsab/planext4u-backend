package adgeography

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
)

type Status struct {
	OriginalChangeID string `json:"original_change_id"`
	Revision         int64  `json:"revision"`
	ChangeID         string `json:"change_id,omitempty"`
	Currency         string `json:"currency"`
	OriginalMinor    int64  `json:"original_minor,string"`
	NetMinor         int64  `json:"net_minor,string"`
	CashCurrent      bool   `json:"cash_current"`
	LineCount        int64  `json:"line_count"`
}
type Summary struct {
	ChangeID       string    `json:"change_id"`
	Revision       int64     `json:"revision"`
	Currency       string    `json:"currency"`
	NetAmountMinor int64     `json:"net_amount_minor,string"`
	LineCount      int64     `json:"line_count"`
	Current        bool      `json:"current"`
	RecordedAt     time.Time `json:"recorded_at"`
}
type SourceLine struct {
	SourceID    string `json:"source_id"`
	PostalCode  string `json:"postal_code"`
	AmountMinor int64  `json:"amount_minor,string"`
	Currency    string `json:"currency"`
}

// NewReadService keeps approved history available when new attribution is off.
func NewReadService(pool *pgxpool.Pool) (*Service, error) {
	if pool == nil {
		return nil, ErrInvalid
	}
	return &Service{pool: pool}, nil
}

func (s *Service) readTransaction(ctx context.Context, tenant, country, original string, guard Guard) (pgx.Tx, Status, error) {
	var status Status
	if guard == nil {
		return nil, status, ErrForbidden
	}
	if !validUUID(tenant) || len(country) != 2 || country[0] < 'A' || country[0] > 'Z' || country[1] < 'A' || country[1] > 'Z' || !adreconciliation.ValidChangeID(original) {
		return nil, status, ErrInvalid
	}
	if s == nil || s.pool == nil {
		return nil, status, ErrUnavailable
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, status, err
	}
	failed := true
	defer func() {
		if failed {
			_ = tx.Rollback(ctx)
		}
	}()
	if err = guard(ctx, tx); err != nil {
		return nil, status, err
	}
	// Reads share the same policy -> franchise lock order as approval. A debit
	// or reapproval cannot change the head halfway through a paginated response.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "franchise:"+tenant+":"+country); err != nil {
		return nil, status, err
	}
	if err = guard(ctx, tx); err != nil {
		return nil, status, err
	}
	err = tx.QueryRow(ctx, `SELECT original_change_id,revision,COALESCE(change_id,''),currency,original_minor,remaining_minor,cash_current,COALESCE(jsonb_array_length(claims->'lines'),0)
 FROM configuration.advertising_geographic_status WHERE original_change_id=$1 AND tenant_id=$2 AND country_code=$3`, original, tenant, country).Scan(&status.OriginalChangeID, &status.Revision, &status.ChangeID, &status.Currency, &status.OriginalMinor, &status.NetMinor, &status.CashCurrent, &status.LineCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status, adreconciliation.ErrNotFound
	}
	if err != nil {
		return nil, status, err
	}
	failed = false
	return tx, status, nil
}

// List pages immutable allocation summaries; the cursor must belong to this
// exact original credit, tenant and country. No geographic proof is fetched.
func (s *Service) List(ctx context.Context, tenant, country, original, before string, limit int, guard Guard) (Status, []Summary, error) {
	if limit < 1 || limit > 100 || before != "" && !adreconciliation.ValidChangeID(before) {
		return Status{}, nil, ErrInvalid
	}
	tx, status, err := s.readTransaction(ctx, tenant, country, original, guard)
	if err != nil {
		return status, nil, err
	}
	defer tx.Rollback(ctx)
	var revision *int64
	if before != "" {
		var value int64
		err = tx.QueryRow(ctx, `SELECT revision FROM configuration.advertising_geographic_allocations WHERE change_id=$1 AND original_change_id=$2 AND tenant_id=$3 AND country_code=$4`, before, original, tenant, country).Scan(&value)
		if errors.Is(err, pgx.ErrNoRows) {
			return status, nil, ErrInvalid
		}
		if err != nil {
			return status, nil, err
		}
		revision = &value
	}
	rows, err := tx.Query(ctx, `SELECT change_id,revision,claims->>'currency',(claims->>'net_amount_minor')::bigint,jsonb_array_length(claims->'lines'),change_id=$6 AND $7,recorded_at
 FROM configuration.advertising_geographic_allocations WHERE original_change_id=$1 AND tenant_id=$2 AND country_code=$3 AND ($4::bigint IS NULL OR revision<$4) ORDER BY revision DESC LIMIT $5`, original, tenant, country, revision, limit, status.ChangeID, status.CashCurrent)
	if err != nil {
		return status, nil, err
	}
	items := []Summary{}
	for rows.Next() {
		var v Summary
		if err = rows.Scan(&v.ChangeID, &v.Revision, &v.Currency, &v.NetAmountMinor, &v.LineCount, &v.Current, &v.RecordedAt); err != nil {
			rows.Close()
			return status, nil, err
		}
		items = append(items, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return status, nil, err
	}
	if err = guard(ctx, tx); err != nil {
		return status, nil, err
	}
	return status, items, tx.Commit(ctx)
}

// Lines pages one immutable allocation rather than putting a national postal
// distribution into a single API response. Amounts and source IDs are owned facts.
func (s *Service) Lines(ctx context.Context, tenant, country, original, change, after string, limit int, guard Guard) ([]SourceLine, error) {
	if !adreconciliation.ValidChangeID(change) || limit < 1 || limit > 100 || len(after) > 10 {
		return nil, ErrInvalid
	}
	for _, c := range after {
		if c < '0' || c > '9' {
			return nil, ErrInvalid
		}
	}
	tx, _, err := s.readTransaction(ctx, tenant, country, original, guard)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var exists bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.advertising_geographic_allocations WHERE change_id=$1 AND original_change_id=$2 AND tenant_id=$3 AND country_code=$4)`, change, original, tenant, country).Scan(&exists)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, adreconciliation.ErrNotFound
	}
	if after != "" {
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.advertising_geographic_allocation_lines WHERE change_id=$1 AND original_change_id=$2 AND tenant_id=$3 AND country_code=$4 AND postal_code=$5)`, change, original, tenant, country, after).Scan(&exists)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, ErrInvalid
		}
	}
	rows, err := tx.Query(ctx, `SELECT source_id::text,postal_code,amount_minor,currency FROM configuration.advertising_geographic_allocation_lines WHERE change_id=$1 AND original_change_id=$2 AND tenant_id=$3 AND country_code=$4 AND postal_code>$5 ORDER BY postal_code LIMIT $6`, change, original, tenant, country, after, limit)
	if err != nil {
		return nil, err
	}
	items := []SourceLine{}
	for rows.Next() {
		var v SourceLine
		if err = rows.Scan(&v.SourceID, &v.PostalCode, &v.AmountMinor, &v.Currency); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if err = guard(ctx, tx); err != nil {
		return nil, err
	}
	return items, tx.Commit(ctx)
}
