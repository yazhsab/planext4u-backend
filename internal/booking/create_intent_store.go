package booking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

type createIntent struct {
	Tender               *purchasetender.Plan    `json:"Tender,omitempty"`
	Supplier             *supplierterms.Snapshot `json:"Supplier,omitempty"`
	ServiceReach         string                  `json:"ServiceReach,omitempty"`
	ID, Key              string
	Scope                Scope
	Request              CreateBookingRequest
	Offering             Offering
	Slot                 Slot
	Address              ServiceAddress
	Policy               Policy
	Amount               Money
	ExpiresAt, CreatedAt time.Time
	Progress             createProgress `json:"-"`
	State, Token         string         `json:"-"`
	Attempts             int            `json:"-"`
}
type createProgress struct {
	Cash                     purchasetender.CashProgress
	WalletDebitID, PaymentID string
	CancellationRequired     bool
}

const createIntentSelect = `SELECT authorized_terms,progress,state,COALESCE(lease_token::text,''),attempts,request_fingerprint,tenant_id::text,country,customer_identity_id::text,id::text,idempotency_key,hold_id::text,slot_id::text FROM booking.creation_intents`

func scanCreateIntent(row pgx.Row) (createIntent, bool, error) {
	var value createIntent
	var payload, progress []byte
	var state, token, fingerprint, id, key, holdID, slotID string
	var scope Scope
	var attempts int
	err := row.Scan(&payload, &progress, &state, &token, &attempts, &fingerprint, &scope.TenantID, &scope.Country, &scope.CustomerID, &id, &key, &holdID, &slotID)
	if errors.Is(err, pgx.ErrNoRows) {
		return value, false, nil
	}
	if err != nil {
		return value, false, err
	}
	if json.Unmarshal(payload, &value) != nil || json.Unmarshal(progress, &value.Progress) != nil || value.Scope != scope || value.ID != id || value.Key != key || value.Request.HoldID != holdID || value.Slot.ID != slotID || fingerprint != createFingerprint(value.Request) {
		return createIntent{}, false, ErrIdempotencyConflict
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(payload, &envelope) != nil {
		return createIntent{}, false, ErrIdempotencyConflict
	}
	if _, present := envelope["Tender"]; present && value.Tender == nil || hasBookingTenderRequest(value.Request) && value.Tender == nil {
		return createIntent{}, false, ErrIdempotencyConflict
	}
	value.State, value.Token, value.Attempts = state, token, attempts
	return value, true, nil
}

func createFingerprint(request CreateBookingRequest) string {
	if request.TenderFingerprint != "" || request.WalletPoints != 0 || request.CashWalletMinor != 0 {
		return bookingFingerprint(fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d\x00%d\x00%s", request.HoldID, request.PaymentMethod, request.AddressID, request.HoldQuoteFingerprint, request.WalletPoints, request.CashWalletMinor, request.TenderFingerprint))
	}
	return bookingFingerprint(request.HoldID + "\x00" + string(request.PaymentMethod) + "\x00" + request.AddressID)
}

func (service *PostgresService) claimCreateIntent(ctx context.Context, id string) (createIntent, bool, error) {
	now, token := service.Now(), uuid.NewString()
	return scanCreateIntent(service.pool.QueryRow(ctx, `WITH due AS (
 SELECT id FROM booking.creation_intents WHERE state='ACTIVE' AND (lease_until IS NULL OR lease_until<=$1) AND (($2<>'' AND id::text=$2) OR ($2='' AND next_attempt_at<=$1)) ORDER BY next_attempt_at,id LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE booking.creation_intents i SET lease_token=$3,lease_until=$4,attempts=attempts+1,updated_at=$1 FROM due WHERE i.id=due.id
 RETURNING i.authorized_terms,i.progress,i.state,i.lease_token::text,i.attempts,i.request_fingerprint,i.tenant_id::text,i.country,i.customer_identity_id::text,i.id::text,i.idempotency_key,i.hold_id::text,i.slot_id::text`, now, id, token, now.Add(2*time.Minute)))
}
func (service *PostgresService) saveCreateProgress(ctx context.Context, value createIntent) error {
	payload, err := json.Marshal(value.Progress)
	if err != nil {
		return err
	}
	r, err := service.pool.Exec(ctx, `UPDATE booking.creation_intents SET progress=$1,updated_at=$2 WHERE id=$3 AND state='ACTIVE' AND lease_token=$4 AND lease_until>$2`, payload, service.Now(), value.ID, value.Token)
	if err == nil && r.RowsAffected() != 1 {
		return ErrCreationPending
	}
	return err
}
func (service *PostgresService) releaseCreateIntent(ctx context.Context, value createIntent) error {
	now := service.Now()
	r, err := service.pool.Exec(ctx, `UPDATE booking.creation_intents SET lease_token=NULL,lease_until=NULL,next_attempt_at=$1,updated_at=$2 WHERE id=$3 AND state='ACTIVE' AND lease_token=$4`, now.Add(time.Second*time.Duration(1<<min(value.Attempts, 8))), now, value.ID, value.Token)
	if err == nil && r.RowsAffected() != 1 {
		return ErrCreationPending
	}
	return err
}

func (service *PostgresService) authorizeCreate(ctx context.Context, scope Scope, key string, request CreateBookingRequest) (createIntent, *Booking, bool, error) {
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return createIntent{}, nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = bookingCommandLock(ctx, tx, scope.TenantID, scope.CustomerID, scope.Country+":create:"+key); err != nil {
		return createIntent{}, nil, false, err
	}
	value, found, err := scanCreateIntent(tx.QueryRow(ctx, createIntentSelect+` WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, scope.TenantID, scope.Country, scope.CustomerID, key))
	if err != nil {
		return value, nil, false, err
	}
	if found {
		if createFingerprint(value.Request) != createFingerprint(request) {
			return value, nil, false, ErrIdempotencyConflict
		}
		return value, nil, true, nil
	}
	var replay Booking
	if found, err := loadBookingReplay(ctx, tx, scope.TenantID, scope.Country, scope.CustomerID, "create:"+key, createFingerprint(request), &replay); err != nil {
		return value, nil, false, err
	} else if found {
		replay.scope = scope
		return value, &replay, true, nil
	}
	var status HoldStatus
	var expiry time.Time
	var slotID, postal, heldLocation string
	err = tx.QueryRow(ctx, `SELECT status,expires_at,slot_id::text,COALESCE(postal_code,''),COALESCE(to_jsonb(h)->>'viewer_location_fingerprint','') FROM booking.slot_holds h WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 FOR UPDATE`, request.HoldID, scope.TenantID, scope.Country, scope.CustomerID).Scan(&status, &expiry, &slotID, &postal, &heldLocation)
	if errors.Is(err, pgx.ErrNoRows) {
		return value, nil, false, ErrHoldNotFound
	}
	if err != nil {
		return value, nil, false, err
	}
	now := service.Now()
	if status == HoldExpired || !expiry.After(now) {
		return value, nil, false, ErrHoldExpired
	}
	if status != HoldActive {
		return value, nil, false, ErrInvalidTransition
	}
	// Same slot lock as Hold serializes the conversion of reserved capacity.
	var ignored string
	if err = tx.QueryRow(ctx, `SELECT id::text FROM booking.slots WHERE id=$1 FOR UPDATE`, slotID).Scan(&ignored); err != nil {
		return value, nil, false, err
	}
	offering, err := loadOfferingBySlot(ctx, tx, scope, slotID)
	if err != nil {
		return value, nil, false, err
	}
	if service.discovery != nil || heldLocation != "" {
		if err := lockServiceOfferZone(ctx, tx, scope, offering.ID, offering.ProviderID, postal); err != nil {
			return value, nil, false, err
		}
		// Read the terms again after the current offering and service zone are locked.
		offering, err = loadOfferingBySlot(ctx, tx, scope, slotID)
		if err != nil {
			return value, nil, false, err
		}
	}
	if err = service.validateReviewedHoldPrice(ctx, tx, scope, slotID, offering, request); err != nil {
		return value, nil, false, err
	}
	if err = service.authorizeParticipants(ctx, tx, scope.TenantID, scope.Country, scope.CustomerID, offering.ProviderID); err != nil {
		return value, nil, false, err
	}
	var address ServiceAddress
	err = tx.QueryRow(ctx, `SELECT id::text,revision,label,line1,line2,postal_code,locality,country,latitude,longitude
		FROM commerce.customer_addresses WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND active
		  AND NOT commerce.saved_address_erased(tenant_id,country,customer_identity_id)`, request.AddressID, scope.TenantID, scope.Country, scope.CustomerID).
		Scan(&address.AddressID, &address.Revision, &address.Label, &address.Line1, &address.Line2, &address.PostalCode, &address.Locality, &address.Country, &address.Latitude, &address.Longitude)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !validServiceAddress(address, scope.Country, postal, offering) {
		return value, nil, false, ErrAddressRequired
	}
	if err != nil {
		return value, nil, false, err
	}
	slot, err := loadSlot(ctx, tx, slotID, scope, true, now)
	if err != nil {
		return value, nil, false, err
	}
	policy, err := loadPolicy(ctx, tx, scope.TenantID, scope.Country)
	if err != nil {
		return value, nil, false, err
	}
	amount := offering.Price
	if offering.PaymentMode == PaymentAdvance {
		amount = offering.Advance
	}
	if request.PaymentMethod == payment.MethodWallet {
		if _, ok := service.wallet.(bookingDebitLookup); !ok {
			return value, nil, false, payment.ErrProviderUnavailable
		}
	}
	if _, ok := service.payments.(bookingPaymentLookup); !ok {
		return value, nil, false, payment.ErrProviderUnavailable
	}
	value = createIntent{ID: bookingUUID("booking", scopeKey(scope)+":"+key), Key: key, Scope: scope, Request: request, Offering: offering, Slot: slot, Address: address, Policy: policy, Amount: amount, ExpiresAt: expiry, CreatedAt: now, State: "ACTIVE"}
	if service.supplierTerms != nil {
		terms, termErr := service.supplierTerms.AuthorizeInTransaction(ctx, tx, supplierterms.Request{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID, SourceKind: "BOOKING", SourceID: value.ID, PayeeID: offering.ProviderID, Currency: offering.Price.Currency, GrossMinor: offering.Price.AmountMinor})
		if termErr != nil {
			return value, nil, false, termErr
		}
		value.Supplier = &terms
	}
	if service.cash != nil || hasBookingTenderRequest(request) {
		if service.cash == nil || value.Supplier == nil {
			return value, nil, false, payment.ErrProviderUnavailable
		}
		plan, planErr := bookingTenderPlan(value, request.WalletPoints, request.CashWalletMinor, request.PaymentMethod)
		if planErr != nil {
			return value, nil, false, planErr
		}
		quote, quoteErr := bookingTenderReview(value, plan)
		if quoteErr != nil {
			return value, nil, false, quoteErr
		}
		if request.TenderFingerprint != quote.Fingerprint || request.HoldQuoteFingerprint == "" {
			return value, nil, false, ErrTenderChanged
		}
		if err = service.tenderReady(ctx, tx); err != nil {
			return value, nil, false, err
		}
		value.Tender = &plan
	}
	if service.newActivity {
		if err = service.authorizeParticipants(ctx, tx, scope.TenantID, scope.Country, scope.CustomerID, offering.ProviderID); err != nil {
			return value, nil, false, err
		}
	}
	if (service.discovery != nil || heldLocation != "") && slot.ProviderID != offering.ProviderID {
		return value, nil, false, ErrOfferingNotFound
	}
	value.ServiceReach, err = service.authorizeHeldLocation(ctx, tx, scope, request.AddressID, postal, offering.ProviderID, heldLocation)
	if err != nil {
		return value, nil, false, err
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return value, nil, false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO booking.creation_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,hold_id,slot_id,authorized_terms,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$10,$10)`, value.ID, scope.TenantID, scope.Country, scope.CustomerID, key, createFingerprint(request), request.HoldID, slotID, payload, now)
	if err != nil {
		return value, nil, false, err
	}
	if _, err = tx.Exec(ctx, `UPDATE booking.slot_holds SET status='CONSUMED' WHERE id=$1`, request.HoldID); err != nil {
		return value, nil, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return value, nil, false, mapBookingCommit(err)
	}
	return value, nil, false, nil
}
