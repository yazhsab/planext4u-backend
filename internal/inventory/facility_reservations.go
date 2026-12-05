package inventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type FacilityReservationService interface {
	ReserveAtFacility(Scope, string, string, string, int64, []Line, time.Time) (Reservation, bool, error)
}

func (service *PostgresService) ReserveAtFacility(scope Scope, key, reference, facilityID string, facilityRevision int64, lines []Line, expires time.Time) (Reservation, bool, error) {
	now := service.clock().UTC()
	normalized, fp, e := normalizeRequest(scope, key, reference, lines, expires, now)
	if e != nil || !postgresInventoryScope(scope) || !inventoryUUID(facilityID) || facilityRevision < 1 {
		return Reservation{}, false, ErrInvalidRequest
	}
	for _, l := range normalized {
		if !inventoryUUID(l.VariantID) {
			return Reservation{}, false, ErrInvalidRequest
		}
	}
	digest := sha256.Sum256([]byte(fp + ":facility:" + facilityID + ":" + fmt.Sprint(facilityRevision)))
	fp = hex.EncodeToString(digest[:])
	ctx, cancel := context.WithTimeout(context.Background(), inventoryOperationTimeout)
	defer cancel()
	tx, e := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return Reservation{}, false, e
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, scope.TenantID+":"+scope.Country+":"+key); e != nil {
		return Reservation{}, false, e
	}
	if old, found, e := loadReservationReplay(ctx, tx, scope, key, fp); e != nil {
		return Reservation{}, false, e
	} else if found {
		return old, true, nil
	}
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "qcommerce:"+scope.TenantID); e != nil {
		return Reservation{}, false, e
	}
	var eligible bool
	e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM inventory.facilities f WHERE f.tenant_id=$1 AND f.country=$2 AND f.id=$3 AND f.revision=$4 AND f.active AND (f.parent_id IS NULL OR EXISTS(SELECT 1 FROM inventory.facilities p WHERE p.tenant_id=f.tenant_id AND p.country=f.country AND p.id=f.parent_id AND p.active)))`, scope.TenantID, scope.Country, facilityID, facilityRevision).Scan(&eligible)
	if e != nil {
		return Reservation{}, false, e
	}
	if !eligible {
		return Reservation{}, false, ErrInvalidTransition
	}
	for _, line := range normalized {
		var available int
		e = tx.QueryRow(ctx, `SELECT available_quantity FROM inventory.facility_stock WHERE tenant_id=$1 AND country=$2 AND facility_id=$3 AND variant_id=$4 FOR UPDATE`, scope.TenantID, scope.Country, facilityID, line.VariantID).Scan(&available)
		if errors.Is(e, pgx.ErrNoRows) || e == nil && available < line.Quantity {
			return Reservation{}, false, ErrInsufficientStock
		}
		if e != nil {
			return Reservation{}, false, e
		}
		var ledger int64
		if e = tx.QueryRow(ctx, `SELECT COALESCE(sum(delta),0) FROM inventory.facility_stock_ledger WHERE tenant_id=$1 AND country=$2 AND facility_id=$3 AND variant_id=$4`, scope.TenantID, scope.Country, facilityID, line.VariantID).Scan(&ledger); e != nil {
			return Reservation{}, false, e
		}
		if ledger != int64(available) {
			return Reservation{}, false, ErrInvalidTransition
		}
	}
	v := Reservation{ID: uuid.NewString(), FacilityID: facilityID, TenantID: scope.TenantID, Country: scope.Country, OrderReference: reference, State: StateReserved, Lines: normalized, CreatedAt: now, ExpiresAt: expires.UTC(), UpdatedAt: now}
	b, e := json.Marshal(v)
	if e != nil {
		return Reservation{}, false, e
	}
	_, e = tx.Exec(ctx, `INSERT INTO inventory.reservations(id,tenant_id,country,order_reference,state,idempotency_key,request_fingerprint,response_payload,created_at,expires_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$9)`, v.ID, scope.TenantID, scope.Country, reference, v.State, key, fp, b, now, v.ExpiresAt)
	if e != nil {
		return Reservation{}, false, e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO inventory.facility_reservation_sources(reservation_id,tenant_id,country,facility_id) VALUES($1,$2,$3,$4)`, v.ID, scope.TenantID, scope.Country, facilityID); e != nil {
		return Reservation{}, false, e
	}
	for _, l := range normalized {
		if _, e = tx.Exec(ctx, `INSERT INTO inventory.reservation_lines(reservation_id,variant_id,quantity,restocked_quantity) VALUES($1,$2,$3,0)`, v.ID, l.VariantID, l.Quantity); e != nil {
			return Reservation{}, false, e
		}
		if _, e = tx.Exec(ctx, `UPDATE inventory.facility_stock SET available_quantity=available_quantity-$5,revision=revision+1,updated_at=$6 WHERE tenant_id=$1 AND country=$2 AND facility_id=$3 AND variant_id=$4`, scope.TenantID, scope.Country, facilityID, l.VariantID, l.Quantity, now); e != nil {
			return Reservation{}, false, e
		}
		if _, e = tx.Exec(ctx, `INSERT INTO inventory.facility_stock_ledger(tenant_id,country,facility_id,variant_id,delta,kind,reservation_id,reference,created_at) VALUES($1,$2,$3,$4,$5,'RESERVE',$6,$7,$8)`, scope.TenantID, scope.Country, facilityID, l.VariantID, -l.Quantity, v.ID, reference, now); e != nil {
			return Reservation{}, false, e
		}
	}
	return v, false, tx.Commit(ctx)
}

func loadFacilitySource(ctx context.Context, q inventoryQuerier, scope Scope, id string) (string, error) {
	var exists bool
	if e := q.QueryRow(ctx, `SELECT to_regclass('inventory.facility_reservation_sources') IS NOT NULL`).Scan(&exists); e != nil {
		return "", e
	}
	if !exists {
		return "", nil
	}
	var facility string
	e := q.QueryRow(ctx, `SELECT facility_id::text FROM inventory.facility_reservation_sources WHERE reservation_id=$1 AND tenant_id=$2 AND country=$3`, id, scope.TenantID, scope.Country).Scan(&facility)
	if e == pgx.ErrNoRows {
		return "", nil
	}
	return facility, e
}
func restoreReservationStock(ctx context.Context, tx pgx.Tx, scope Scope, value Reservation, lines []Line, now time.Time) error {
	if value.FacilityID == "" {
		return restorePostgresStock(ctx, tx, scope, lines, now)
	}
	if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "qcommerce:"+scope.TenantID); e != nil {
		return e
	}
	kind := "RELEASE"
	if value.State == StateCommitted {
		kind = "RESTOCK"
	}
	for _, l := range lines {
		r, e := tx.Exec(ctx, `UPDATE inventory.facility_stock SET available_quantity=available_quantity+$5,revision=revision+1,updated_at=$6 WHERE tenant_id=$1 AND country=$2 AND facility_id=$3 AND variant_id=$4 AND available_quantity<=2147483647-$5`, scope.TenantID, scope.Country, value.FacilityID, l.VariantID, l.Quantity, now)
		if e != nil {
			return e
		}
		if r.RowsAffected() != 1 {
			return ErrInvalidTransition
		}
		if _, e = tx.Exec(ctx, `INSERT INTO inventory.facility_stock_ledger(tenant_id,country,facility_id,variant_id,delta,kind,reservation_id,reference,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, scope.TenantID, scope.Country, value.FacilityID, l.VariantID, l.Quantity, kind, value.ID, value.OrderReference, now); e != nil {
			return e
		}
	}
	return nil
}
