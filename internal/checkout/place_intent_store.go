package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Terms are immutable after authorization. Progress contains only references to
// authoritative domain records, never a guessed financial or inventory outcome.
type placeIntent struct {
	PointAuthorizationVersion string `json:"PointAuthorizationVersion,omitempty"`
	CashAuthorizationVersion  string `json:"CashAuthorizationVersion,omitempty"`
	ID, Key                   string
	Fingerprint               string `json:"-"`
	Scope                     Scope
	Quote                     Quote
	Policy                    PricingPolicy
	Method                    string
	Reference                 string
	ReservationExpiresAt      time.Time
	Progress                  placeProgress
	State, Token              string
	Attempts                  int
}
type placeProgress struct {
	CashReservationID string `json:"cash_reservation_id,omitempty"`
	CashDebitID       string `json:"cash_debit_id,omitempty"`
	ReservationID     string `json:"reservation_id,omitempty"`
	WalletDebitID     string `json:"wallet_debit_id,omitempty"`
	PaymentID         string `json:"payment_id,omitempty"`
	OrderID           string `json:"order_id,omitempty"`
}
type placeIntentStore interface {
	loadPlaceIntent(context.Context, Scope, string, string) (placeIntent, bool, error)
	createPlaceIntent(context.Context, placeIntent) (placeIntent, bool, error)
	claimPlaceIntent(context.Context, string) (placeIntent, bool, error)
	claimNextPlaceIntent(context.Context) (placeIntent, bool, error)
	savePlaceProgress(context.Context, placeIntent) error
	finishPlaceIntent(context.Context, placeIntent, string) error
	linkPlaceProcess(context.Context, placeIntent, process) error
}

func (store *PostgresStore) loadPlaceIntent(ctx context.Context, scope Scope, key, fingerprint string) (placeIntent, bool, error) {
	if !postgresCheckoutScope(scope) {
		return placeIntent{}, false, ErrInvalidRequest
	}
	return scanPlaceIntent(store.pool.QueryRow(ctx, `SELECT authorized_terms,progress,state,COALESCE(lease_token::text,''),attempts,request_fingerprint FROM commerce.checkout_place_intents WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, scope.TenantID, scope.Country, scope.CustomerID, key), fingerprint)
}
func (store *PostgresStore) createPlaceIntent(ctx context.Context, value placeIntent) (placeIntent, bool, error) {
	if !postgresCheckoutScope(value.Scope) || !checkoutUUID(value.ID) {
		return placeIntent{}, false, ErrInvalidRequest
	}
	terms := value
	terms.Progress = placeProgress{}
	terms.Token = ""
	terms.State = ""
	terms.Attempts = 0
	payload, err := json.Marshal(terms)
	if err != nil {
		return placeIntent{}, false, err
	}
	now := store.clock().UTC()
	tx, err := store.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return placeIntent{}, false, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "checkout-place:"+value.Scope.TenantID+":"+value.Scope.Country+":"+value.Scope.CustomerID+":"+value.Key); err != nil {
		return placeIntent{}, false, err
	}
	previous, found, err := scanPlaceIntent(tx.QueryRow(ctx, `SELECT authorized_terms,progress,state,COALESCE(lease_token::text,''),attempts,request_fingerprint FROM commerce.checkout_place_intents WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, value.Scope.TenantID, value.Scope.Country, value.Scope.CustomerID, value.Key), value.Fingerprint)
	if err != nil {
		return placeIntent{}, false, err
	}
	if found {
		return previous, true, tx.Commit(ctx)
	}
	if err = store.authorizeNewActivity(ctx, tx, value.Scope, value.Quote); err != nil {
		return placeIntent{}, false, err
	}
	if !validQuoteGeography(value.Scope, value.Quote) {
		return placeIntent{}, false, ErrCommercialTerms
	}
	if len(value.Quote.GeographyDecisions) > 0 {
		if store.geography == nil {
			return placeIntent{}, false, ErrCommercialTerms
		}
		if err = store.geography.ValidateInTransaction(ctx, tx, geoScope(value.Scope), value.Quote.GeographyDecisions); err != nil {
			return placeIntent{}, false, ErrCommercialTerms
		}
	}
	if err = store.validateQCommerceAuthorization(ctx, tx, value); err != nil {
		return placeIntent{}, false, err
	}
	// Recheck after any geography/inventory authority waits, at first durable authorization.
	if err = store.authorizeNewActivity(ctx, tx, value.Scope, value.Quote); err != nil {
		return placeIntent{}, false, err
	}
	if err = store.validatePromotionAuthorization(ctx, tx, value); err != nil {
		if errors.Is(err, ErrPromotionInvalid) {
			return store.refusePromotionIntent(ctx, tx, value, payload, now)
		}
		return placeIntent{}, false, err
	}
	// Keep the exact command lock when the final database-clock fence refuses
	// an expired promotion. Its definite zero-effect outcome is durably recorded,
	// so a delayed original request can never later authorize this same key.
	insert, err := tx.Begin(ctx)
	if err != nil {
		return placeIntent{}, false, err
	}
	result, err := insert.Exec(ctx, `INSERT INTO commerce.checkout_place_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,authorized_terms,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$8,$8) ON CONFLICT(tenant_id,country,customer_identity_id,idempotency_key) DO NOTHING`, value.ID, value.Scope.TenantID, value.Scope.Country, value.Scope.CustomerID, value.Key, checkoutFingerprint(value.Fingerprint), payload, now)
	if err != nil {
		if rollbackErr := insert.Rollback(ctx); rollbackErr != nil {
			return placeIntent{}, false, rollbackErr
		}
		if promotionFenceRefused(err) {
			return store.refusePromotionIntent(ctx, tx, value, payload, now)
		}
		return placeIntent{}, false, fmt.Errorf("persist authorized checkout intent: %w", err)
	}
	if err = insert.Commit(ctx); err != nil {
		return placeIntent{}, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return placeIntent{}, false, err
	}
	var saved placeIntent
	saved, found, err = store.loadPlaceIntent(ctx, value.Scope, value.Key, value.Fingerprint)
	if err == nil && !found {
		err = ErrPlacementPending
	}
	return saved, result.RowsAffected() == 0, err
}
func (store *PostgresStore) claimPlaceIntent(ctx context.Context, id string) (placeIntent, bool, error) {
	return store.claimPlace(ctx, id)
}
func (store *PostgresStore) claimNextPlaceIntent(ctx context.Context) (placeIntent, bool, error) {
	return store.claimPlace(ctx, "")
}
func (store *PostgresStore) claimPlace(ctx context.Context, id string) (placeIntent, bool, error) {
	now, token := store.clock().UTC(), uuid.NewString()
	// A request may retry immediately. Workers respect the failure backoff.
	return scanPlaceIntent(store.pool.QueryRow(ctx, `WITH due AS (
 SELECT id FROM commerce.checkout_place_intents WHERE state='ACTIVE' AND (lease_until IS NULL OR lease_until<=$1) AND (($2<>'' AND id::text=$2) OR ($2='' AND next_attempt_at<=$1)) ORDER BY next_attempt_at,id LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE commerce.checkout_place_intents i SET lease_token=$3,lease_until=$4,attempts=attempts+1,updated_at=$1 FROM due WHERE i.id=due.id RETURNING authorized_terms,progress,state,lease_token::text,attempts,request_fingerprint`, now, id, token, now.Add(2*time.Minute)), "")
}
func scanPlaceIntent(row pgx.Row, fingerprint string) (placeIntent, bool, error) {
	var value placeIntent
	var terms, progress []byte
	var stored string
	err := row.Scan(&terms, &progress, &value.State, &value.Token, &value.Attempts, &stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return value, false, nil
	}
	if err != nil {
		return value, false, err
	}
	state, token, attempts := value.State, value.Token, value.Attempts
	if json.Unmarshal(terms, &value) != nil || json.Unmarshal(progress, &value.Progress) != nil {
		return placeIntent{}, false, ErrInvalidRequest
	}
	value.State, value.Token, value.Attempts = state, token, attempts
	value.Quote.scope = value.Scope
	value.Fingerprint = value.Quote.ID + "\x00" + value.Method
	if stored != checkoutFingerprint(value.Fingerprint) || (fingerprint != "" && stored != checkoutFingerprint(fingerprint)) {
		return placeIntent{}, false, ErrIdempotencyConflict
	}
	return value, true, nil
}
func (store *PostgresStore) savePlaceProgress(ctx context.Context, value placeIntent) error {
	payload, err := json.Marshal(value.Progress)
	if err != nil {
		return err
	}
	result, err := store.pool.Exec(ctx, `UPDATE commerce.checkout_place_intents SET progress=$1,updated_at=$2 WHERE id=$3 AND state='ACTIVE' AND lease_token=$4 AND lease_until>$2`, payload, store.clock().UTC(), value.ID, value.Token)
	if err == nil && result.RowsAffected() != 1 {
		return ErrPlacementPending
	}
	return err
}
func (store *PostgresStore) finishPlaceIntent(ctx context.Context, value placeIntent, state string) error {
	if state != "ACTIVE" && state != "COMPLETED" && state != "CANCELLED" {
		return ErrInvalidRequest
	}
	var next any
	if state == "ACTIVE" {
		next = store.clock().UTC().Add(time.Second * time.Duration(1<<min(value.Attempts, 8)))
	}
	result, err := store.pool.Exec(ctx, `UPDATE commerce.checkout_place_intents SET state=$1,next_attempt_at=$2,lease_token=NULL,lease_until=NULL,updated_at=$3 WHERE id=$4 AND state='ACTIVE' AND lease_token=$5`, state, next, store.clock().UTC(), value.ID, value.Token)
	if err == nil && result.RowsAffected() != 1 {
		return ErrPlacementPending
	}
	return err
}
func (store *PostgresStore) linkPlaceProcess(ctx context.Context, value placeIntent, p process) error {
	// The process link is durable before Commit/PLACED. A callback arriving at
	// any later point has a checkout-owned target, including cancellation/refund.
	tx, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	err = tx.QueryRow(ctx, `SELECT id::text FROM commerce.checkout_place_intents WHERE id=$1 AND lease_token=$2 AND state='ACTIVE' AND lease_until>$3 FOR UPDATE`, value.ID, value.Token, store.clock().UTC()).Scan(&id)
	if err != nil {
		return ErrPlacementPending
	}
	_, err = tx.Exec(ctx, `INSERT INTO commerce.checkout_processes(payment_id,tenant_id,country,customer_identity_id,process_type,reservation_id,order_id,wallet_debit_id,created_at,recovery_next_at) VALUES($1,$2,$3,$4,'CHECKOUT',$5,$6,$7,$8,$8) ON CONFLICT(payment_id) DO NOTHING`, value.Progress.PaymentID, p.scope.TenantID, p.scope.Country, p.scope.CustomerID, p.reservationID, p.orderID, nullableUUID(p.walletDebitID), store.clock().UTC())
	if err != nil {
		return err
	}
	var matches bool
	err = tx.QueryRow(ctx, `SELECT tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND process_type='CHECKOUT' AND reservation_id=$5 AND order_id=$6 AND COALESCE(wallet_debit_id::text,'')=$7 FROM commerce.checkout_processes WHERE payment_id=$1`, value.Progress.PaymentID, p.scope.TenantID, p.scope.Country, p.scope.CustomerID, p.reservationID, p.orderID, p.walletDebitID).Scan(&matches)
	if err != nil {
		return err
	}
	if !matches {
		return ErrIdempotencyConflict
	}
	return tx.Commit(ctx)
}
