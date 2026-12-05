package order

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const carrierDeliveryReason = "Carrier delivery evidence verified"

var ErrCarrierDeliveryUnavailable = errors.New("carrier delivery acknowledgment unavailable")

// CarrierProviderAuthority represents the configured provider generations. The
// database checks the independent generation and source-owner grants as well.
type CarrierProviderAuthority interface {
	CarrierAuthorityActive(authorityID, generationID, tenantID, country string) bool
}

type CarrierDeliveryRequest struct {
	Scope
	VendorID         string
	OrderID          string
	ShipmentID       string
	BindingID        string
	EventID          string
	ExpectedRevision int64
}

type CarrierDeliveryReceipt struct {
	BindingID      string
	OrderRevision  int64
	SourceRevision int64
	AcknowledgedAt time.Time
	Replayed       bool
}

type PostgresCarrierDeliveryAcknowledger struct {
	orders    *PostgresService
	authority CarrierProviderAuthority
}

func NewPostgresCarrierDeliveryAcknowledger(orders *PostgresService, authority CarrierProviderAuthority) (*PostgresCarrierDeliveryAcknowledger, error) {
	if orders == nil || authority == nil {
		return nil, ErrInvalidRequest
	}
	return &PostgresCarrierDeliveryAcknowledger{orders: orders, authority: authority}, nil
}

// Acknowledge is an internal owner operation. Only the exact stored witness
// can reserve an acknowledgment. A deferred database check requires the normal
// Order projection and notification to commit with that acknowledgment.
func (a *PostgresCarrierDeliveryAcknowledger) Acknowledge(ctx context.Context, request CarrierDeliveryRequest) (CarrierDeliveryReceipt, error) {
	if !postgresOrderScope(request.Scope) || !validCarrierIdentity(request.TenantID) || !validCarrierIdentity(request.CustomerID) ||
		!validCarrierIdentity(request.VendorID) || !validCarrierIdentity(request.OrderID) || !validCarrierIdentity(request.BindingID) ||
		(request.ShipmentID != "" && !validCarrierIdentity(request.ShipmentID)) || !safeID(request.EventID) ||
		request.ExpectedRevision < 1 || request.ExpectedRevision >= 9007199254740991 {
		return CarrierDeliveryReceipt{}, ErrInvalidRequest
	}
	tx, err := a.orders.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return CarrierDeliveryReceipt{}, carrierDeliveryDatabaseError(err)
	}
	defer tx.Rollback(ctx)
	var authorityID, generationID string
	receipt := CarrierDeliveryReceipt{BindingID: request.BindingID}
	const prepare = `SELECT authority_id,generation_id::text,order_revision,source_revision,acknowledged_at,replayed
		FROM ordering.prepare_carrier_delivery_ack($1,$2,$3,$4,$5,NULLIF($6,'')::uuid,$7,$8,$9)`
	if err := tx.QueryRow(ctx, prepare, request.TenantID, request.Country, request.CustomerID, request.VendorID, request.OrderID,
		request.ShipmentID, request.BindingID, request.EventID, request.ExpectedRevision).
		Scan(&authorityID, &generationID, &receipt.OrderRevision, &receipt.SourceRevision, &receipt.AcknowledgedAt, &receipt.Replayed); err != nil {
		return CarrierDeliveryReceipt{}, carrierDeliveryDatabaseError(err)
	}
	if !a.authority.CarrierAuthorityActive(authorityID, generationID, request.TenantID, request.Country) {
		return CarrierDeliveryReceipt{}, ErrOrderNotFound
	}
	receipt.AcknowledgedAt = receipt.AcknowledgedAt.UTC()
	if receipt.Replayed {
		return receipt, nil
	}
	value, found, err := loadPostgresOrder(ctx, tx, request.Scope, request.OrderID, true)
	if err != nil {
		return CarrierDeliveryReceipt{}, err
	}
	if !found || value.Revision+1 != receipt.OrderRevision {
		return CarrierDeliveryReceipt{}, ErrRevisionConflict
	}
	if err := applyVerifiedCarrierDelivery(&value, request, receipt.AcknowledgedAt); err != nil {
		return CarrierDeliveryReceipt{}, err
	}
	value.Revision++
	value.UpdatedAt = receipt.AcknowledgedAt
	value.AllowedActions = orderActions(value)
	if err := persistPostgresOrder(ctx, tx, value, false); err != nil {
		return CarrierDeliveryReceipt{}, err
	}
	if err := queuePostgresOrderNotification(ctx, tx, value, receipt.AcknowledgedAt); err != nil {
		return CarrierDeliveryReceipt{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CarrierDeliveryReceipt{}, carrierDeliveryDatabaseError(err)
	}
	return receipt, nil
}

func applyVerifiedCarrierDelivery(value *Order, request CarrierDeliveryRequest, stamp time.Time) error {
	entry := TimelineEvent{Status: StatusDeliveredPendingConfirmation, Actor: "CARRIER", Reason: carrierDeliveryReason, CreatedAt: stamp}
	if request.ShipmentID == "" {
		if len(value.Shipments) != 0 || value.Status != StatusReadyForHandover || value.Revision != request.ExpectedRevision || value.Proof != nil {
			return ErrRevisionConflict
		}
		value.Status = entry.Status
		value.Timeline = append(value.Timeline, entry)
		return nil
	}
	index := shipmentIndex(*value, request.ShipmentID)
	if index < 0 {
		return ErrOrderNotFound
	}
	part := &value.Shipments[index]
	if part.VendorID != request.VendorID || part.Revision != request.ExpectedRevision || part.Status != StatusReadyForHandover || part.Proof != nil {
		return ErrRevisionConflict
	}
	part.Status = entry.Status
	part.Revision++
	part.UpdatedAt = stamp
	part.AllowedActions = shipmentActions(part.Status)
	part.Timeline = append(part.Timeline, entry)
	aggregateShipments(value, stamp)
	return nil
}

func validCarrierIdentity(value string) bool {
	return orderUUID(value) && value != uuid.Nil.String()
}

func carrierDeliveryDatabaseError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrOrderNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "22023" {
			return ErrInvalidRequest
		}
		return fmt.Errorf("%w (%s)", ErrCarrierDeliveryUnavailable, pgErr.Code)
	}
	return fmt.Errorf("%w: %v", ErrCarrierDeliveryUnavailable, err)
}
