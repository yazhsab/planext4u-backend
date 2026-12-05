package vendorqueue

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

type PostgresRepository struct{ pool *pgxpool.Pool }

func NewPostgresRepository(pool *pgxpool.Pool) (*PostgresRepository, error) {
	if pool == nil {
		return nil, ErrInvalid
	}
	return &PostgresRepository{pool}, nil
}
func (repo *PostgresRepository) Approved(ctx context.Context, scope Scope) (bool, error) {
	var approved bool
	err := repo.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM supply.vendor_applications WHERE tenant_id=$1 AND country=$2 AND vendor_identity_id=$3 AND status='APPROVED' AND verified)
 AND identity.participant_is_operational($1::text,$2::text,$3::text)`, scope.TenantID, scope.Country, scope.VendorID).Scan(&approved)
	return approved, err
}

// Source ownership filters are inside every UNION branch; no cross-tenant IDs,
// customer identities, OTPs or raw source snapshots enter the public queue DTO.
const referenceQuery = `WITH queue AS (
 SELECT o.id,'PRODUCT'::text kind,o.customer_identity_id,COALESCE(s.updated_at,o.updated_at) updated_at,COALESCE(s.status,o.status) status FROM ordering.orders o LEFT JOIN ordering.shipments s ON s.order_id=o.id AND s.tenant_id=o.tenant_id AND s.country=o.country AND s.customer_identity_id=o.customer_identity_id AND s.vendor_identity_id=$3
 WHERE o.tenant_id=$1 AND o.country=$2 AND o.checkout_snapshot @> $4::jsonb AND o.status<>'PENDING_PAYMENT'
 UNION ALL
 SELECT b.id,'SERVICE',b.customer_identity_id,b.updated_at,b.status FROM booking.bookings b
 WHERE b.tenant_id=$1 AND b.country=$2 AND b.provider_id=$3 AND b.status<>'PENDING_PAYMENT'
 UNION ALL
 SELECT f.id,'FOOD',f.customer_identity_id,f.updated_at,f.status FROM food.orders f JOIN food.restaurants r
 ON r.id=f.restaurant_id AND r.tenant_id=f.tenant_id AND r.country=f.country
 WHERE f.tenant_id=$1 AND f.country=$2 AND r.owner_identity_id=$3 AND f.status<>'PENDING_PAYMENT'
 AND (f.status<>'PENDING_RESTAURANT' OR f.payment_status IN ('CAPTURED','RECONCILED'))
) `

func referenceArgs(scope Scope) []any {
	match, _ := json.Marshal(map[string]any{"lines": []any{map[string]string{"vendor_id": scope.VendorID}}})
	return []any{scope.TenantID, scope.Country, scope.VendorID, match}
}
func (repo *PostgresRepository) List(ctx context.Context, scope Scope, cursor *Cursor, limit int) ([]Reference, error) {
	args := referenceArgs(scope)
	query := referenceQuery + `SELECT id::text,kind,customer_identity_id::text,updated_at FROM queue WHERE true`
	if scope.View == "active" {
		query += ` AND status NOT IN ('COMPLETED','DELIVERED','REJECTED','DECLINED','CANCELLED','TIMED_OUT','RETURNED','REFUNDED')`
	}
	if scope.View == "history" {
		query += ` AND status IN ('COMPLETED','DELIVERED','REJECTED','DECLINED','CANCELLED','TIMED_OUT','RETURNED','REFUNDED')`
	}
	if cursor != nil {
		query += ` AND (updated_at,kind,id::text)<($5,$6,$7)`
		args = append(args, cursor.At, cursor.Kind, cursor.ID)
	}
	args = append(args, limit)
	if cursor == nil {
		query += ` ORDER BY updated_at DESC,kind DESC,id DESC LIMIT $5`
	} else {
		query += ` ORDER BY updated_at DESC,kind DESC,id DESC LIMIT $8`
	}
	rows, err := repo.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Reference{}
	for rows.Next() {
		var ref Reference
		if err := rows.Scan(&ref.ID, &ref.Kind, &ref.CustomerID, &ref.UpdatedAt); err != nil {
			return nil, err
		}
		result = append(result, ref)
	}
	return result, rows.Err()
}
func (repo *PostgresRepository) Find(ctx context.Context, scope Scope, kind, id string) (Reference, error) {
	args := append(referenceArgs(scope), kind, id)
	var ref Reference
	err := repo.pool.QueryRow(ctx, referenceQuery+`SELECT id::text,kind,customer_identity_id::text,updated_at FROM queue WHERE kind=$5 AND id=$6`, args...).Scan(&ref.ID, &ref.Kind, &ref.CustomerID, &ref.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Reference{}, ErrNotFound
	}
	if err != nil {
		return Reference{}, ErrUnavailable
	}
	return ref, nil
}

// Dashboard derives queue counts and completed sales from the same source
// records, never from independently seeded supply.work_items.
func (repo *PostgresRepository) Dashboard(ctx context.Context, scope Scope) (int, order.Money, error) {
	var open int
	if err := repo.pool.QueryRow(ctx, referenceQuery+`SELECT count(*) FROM queue WHERE status NOT IN ('COMPLETED','DELIVERED','REJECTED','DECLINED','CANCELLED','TIMED_OUT','RETURNED','REFUNDED')`, referenceArgs(scope)...).Scan(&open); err != nil {
		return 0, order.Money{}, err
	}
	rows, err := repo.pool.Query(ctx, `WITH revenue AS (
 SELECT COALESCE((line->'line_total'->>'amount_minor')::bigint,0)-COALESCE((line->>'discount_minor')::bigint,0)
 +CASE WHEN o.checkout_snapshot->>'product_tax_treatment'='EXCLUSIVE' THEN COALESCE((line->>'tax_minor')::bigint,0) ELSE 0 END amount,
 o.checkout_snapshot->'total'->>'currency' currency
 FROM ordering.orders o CROSS JOIN LATERAL jsonb_array_elements(o.checkout_snapshot->'lines') line
 WHERE o.tenant_id=$1 AND o.country=$2 AND (o.status='COMPLETED' OR EXISTS(SELECT 1 FROM ordering.shipments s WHERE s.order_id=o.id AND s.tenant_id=o.tenant_id AND s.country=o.country AND s.vendor_identity_id=$3::uuid AND s.status='COMPLETED')) AND line->>'vendor_id'=$3::text
 UNION ALL SELECT f.total_minor,f.currency::text FROM food.orders f JOIN food.restaurants r ON r.id=f.restaurant_id AND r.tenant_id=f.tenant_id AND r.country=f.country
 WHERE f.tenant_id=$1 AND f.country=$2 AND r.owner_identity_id=$3::uuid AND f.status='DELIVERED'
 UNION ALL SELECT b.price_minor,b.currency::text FROM booking.bookings b WHERE b.tenant_id=$1 AND b.country=$2 AND b.provider_id=$3::uuid AND b.status='COMPLETED'
 ) SELECT COALESCE(sum(amount),0)::bigint,currency FROM revenue GROUP BY currency`, scope.TenantID, scope.Country, scope.VendorID)
	if err != nil {
		return 0, order.Money{}, err
	}
	defer rows.Close()
	sales := order.Money{Currency: map[string]string{"IN": "INR", "NG": "NGN"}[scope.Country]}
	found := false
	for rows.Next() {
		if found {
			return 0, order.Money{}, ErrConflict
		}
		if err := rows.Scan(&sales.AmountMinor, &sales.Currency); err != nil {
			return 0, order.Money{}, err
		}
		found = true
	}
	if err := rows.Err(); err != nil {
		return 0, order.Money{}, err
	}
	if sales.Currency == "" {
		return 0, order.Money{}, ErrUnavailable
	}
	return open, sales, nil
}
