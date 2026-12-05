package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type refillIntent struct {
	ID, Key, Reference string
	Scope              Scope
	Offer              wallet.RefillOffer
	PointsExpiresAfter time.Duration
	Method             payment.Method
	ExpiresAt          time.Time
	State, Token       string `json:"-"`
	Attempts           int    `json:"-"`
}
type refillIntentStore interface {
	loadRefillIntent(context.Context, Scope, string, string) (refillIntent, bool, error)
	createRefillIntent(context.Context, refillIntent) (refillIntent, bool, error)
	claimRefillIntent(context.Context, string) (refillIntent, bool, error)
	finishRefillIntent(context.Context, refillIntent, string) error
}

type storedRefillOffer struct {
	wallet.RefillOffer
	ExpiresAfterNanos time.Duration `json:"expires_after_ns"`
}

func (service *Service) creditPurchasedRefill(value refillProcess, paid payment.Payment) (wallet.LedgerEntry, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if service.store != nil {
		settlement, ok := service.store.(interface {
			withRefillSettlement(context.Context, Scope, string, func() (wallet.LedgerEntry, bool, error)) (wallet.LedgerEntry, bool, error)
		})
		if !ok {
			return wallet.LedgerEntry{}, false, ErrCommercialTerms
		}
		return settlement.withRefillSettlement(ctx, value.scope, paid.ID, func() (wallet.LedgerEntry, bool, error) { return service.creditPurchasedRefillLocked(ctx, value, paid) })
	}
	return service.creditPurchasedRefillLocked(ctx, value, paid)
}

func (service *Service) creditPurchasedRefillLocked(ctx context.Context, value refillProcess, paid payment.Payment) (wallet.LedgerEntry, bool, error) {
	actual, err := service.deps.Payment.Get(payment.Scope{TenantID: value.scope.TenantID, Country: value.scope.Country, CustomerID: value.scope.CustomerID}, paid.ID)
	if err != nil {
		return wallet.LedgerEntry{}, false, err
	}
	if actual.ID != paid.ID || actual.OrderReference != paid.OrderReference || actual.Amount != paid.Amount || actual.Method != paid.Method {
		return wallet.LedgerEntry{}, false, payment.ErrReconciliation
	}
	if actual.Status == payment.StatusRefundRequested || actual.Status == payment.StatusRefundSubmitted || actual.Status == payment.StatusRefundFailed {
		return wallet.LedgerEntry{}, false, ErrPlacementPending
	}
	if actual.Status == payment.StatusRefunded {
		return wallet.LedgerEntry{}, false, ErrPlacementCancelled
	}
	if actual.Status != payment.StatusCaptured && actual.Status != payment.StatusReconciled {
		return wallet.LedgerEntry{}, false, payment.ErrReconciliation
	}
	paid = actual
	if value.offer.Points < 1 || value.offer.BonusPoints < 0 || value.offer.Points > math.MaxInt64-value.offer.BonusPoints || paid.Amount.AmountMinor != value.offer.Price.AmountMinor || paid.Amount.Currency != value.offer.Price.Currency || paid.Method != payment.MethodRazorpay && paid.Method != payment.MethodPaystack {
		return wallet.LedgerEntry{}, false, payment.ErrReconciliation
	}
	points := value.offer.Points + value.offer.BonusPoints
	key := "wallet-refill-credit-" + paid.ID
	scope := wallet.Scope{TenantID: value.scope.TenantID, Country: value.scope.Country, CustomerID: value.scope.CustomerID}
	if reader, ok := service.deps.Wallet.(interface {
		FindCreditByCommand(context.Context, wallet.Scope, string) (wallet.LedgerEntry, bool, error)
	}); ok {
		entry, found, err := reader.FindCreditByCommand(ctx, scope, key)
		if err != nil {
			return wallet.LedgerEntry{}, false, err
		}
		if found {
			if entry.Category != "WALLET_REFILL" || entry.SourceReference != paid.ID || entry.DeltaPoints != points || entry.OriginalExpiryAt == nil {
				return wallet.LedgerEntry{}, false, payment.ErrReconciliation
			}
			return entry, true, nil
		}
	}
	if value.offer.ExpiresAfter <= 0 || value.offer.ExpiresAfter > 3*365*24*time.Hour {
		return wallet.LedgerEntry{}, false, ErrCommercialTerms
	}
	if service.store != nil {
		store, ok := service.store.(interface {
			reserveRefillCreditExpiry(Scope, string, time.Duration) (time.Time, error)
		})
		if !ok {
			return wallet.LedgerEntry{}, false, ErrCommercialTerms
		}
		expiry, err := store.reserveRefillCreditExpiry(value.scope, paid.ID, value.offer.ExpiresAfter)
		if err != nil {
			return wallet.LedgerEntry{}, false, err
		}
		value.creditExpiresAt = expiry
	} else {
		service.mu.Lock()
		current := service.refills[paid.ID]
		if current.creditExpiresAt.IsZero() {
			current.creditExpiresAt = service.clock().UTC().Add(value.offer.ExpiresAfter)
			service.refills[paid.ID] = current
		}
		value.creditExpiresAt = current.creditExpiresAt
		service.mu.Unlock()
	}
	if !service.clock().UTC().Before(value.creditExpiresAt) {
		// A reserved expiry can survive a crash before Credit committed. Never
		// extend that authority or strand captured money behind an expired lot.
		reader, ok := service.deps.Wallet.(interface {
			FindCreditByCommand(context.Context, wallet.Scope, string) (wallet.LedgerEntry, bool, error)
		})
		if !ok {
			return wallet.LedgerEntry{}, false, payment.ErrProviderUnavailable
		}
		entry, found, err := reader.FindCreditByCommand(ctx, scope, key)
		if err != nil {
			return wallet.LedgerEntry{}, false, err
		}
		if found {
			if entry.Category != "WALLET_REFILL" || entry.SourceReference != paid.ID || entry.DeltaPoints != points || entry.OriginalExpiryAt == nil {
				return wallet.LedgerEntry{}, false, payment.ErrReconciliation
			}
			return entry, true, nil
		}
		once, ok := service.deps.Payment.(interface {
			RequestRefundOnce(context.Context, payment.Scope, string, payment.Money, string) (payment.Payment, error)
		})
		if !ok {
			return wallet.LedgerEntry{}, false, payment.ErrProviderUnavailable
		}
		refunded, err := once.RequestRefundOnce(ctx, payment.Scope{TenantID: value.scope.TenantID, Country: value.scope.Country, CustomerID: value.scope.CustomerID}, paid.ID, paid.Amount, "Wallet refill allocation expired before points were credited")
		if refunded.ID != paid.ID || refunded.OrderReference != paid.OrderReference || refunded.Method != paid.Method || refunded.Amount != paid.Amount || refunded.RefundAmount == nil || *refunded.RefundAmount != paid.Amount {
			if err != nil {
				return wallet.LedgerEntry{}, false, err
			}
			return wallet.LedgerEntry{}, false, payment.ErrReconciliation
		}
		if refunded.Status == payment.StatusRefunded {
			return wallet.LedgerEntry{}, false, ErrPlacementCancelled
		}
		return wallet.LedgerEntry{}, false, ErrPlacementPending
	}
	return service.deps.Wallet.Credit(scope, key, "WALLET_REFILL", paid.ID, points, value.creditExpiresAt)
}

func (store *PostgresStore) withRefillSettlement(ctx context.Context, scope Scope, paymentID string, run func() (wallet.LedgerEntry, bool, error)) (wallet.LedgerEntry, bool, error) {
	connection, err := store.pool.Acquire(ctx)
	if err != nil {
		return wallet.LedgerEntry{}, false, err
	}
	defer connection.Release()
	lockKey := "wallet-refill-settlement:" + scope.TenantID + ":" + scope.Country + ":" + scope.CustomerID + ":" + paymentID
	var locked bool
	if err = connection.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1,0))`, lockKey).Scan(&locked); err != nil {
		return wallet.LedgerEntry{}, false, err
	}
	if !locked {
		return wallet.LedgerEntry{}, false, ErrPlacementPending
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var unlocked bool
		if err := connection.QueryRow(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended($1,0))`, lockKey).Scan(&unlocked); err != nil || !unlocked {
			_ = connection.Conn().Close(unlockCtx)
		}
	}()
	return run()
}

func (store *PostgresStore) reserveRefillCreditExpiry(scope Scope, paymentID string, duration time.Duration) (time.Time, error) {
	ctx, cancel := context.WithTimeout(context.Background(), checkoutStoreTimeout)
	defer cancel()
	var expiry time.Time
	err := store.pool.QueryRow(ctx, `UPDATE commerce.checkout_processes SET refill_credit_expires_at=COALESCE(refill_credit_expires_at,$1) WHERE payment_id=$2 AND tenant_id=$3 AND country=$4 AND customer_identity_id=$5 AND process_type='WALLET_REFILL' RETURNING refill_credit_expires_at`, store.clock().UTC().Add(duration), paymentID, scope.TenantID, scope.Country, scope.CustomerID).Scan(&expiry)
	return expiry, err
}

func refillFingerprint(offer string, method payment.Method) string {
	return offer + "\x00" + string(method)
}
func refillPaymentKey(value refillIntent) string { return deterministicID("refill-payment", value.ID) }

func (service *Service) createRefillDurably(ctx context.Context, store refillIntentStore, scope Scope, key, offerID string, method payment.Method) (WalletRefillResult, bool, error) {
	if ctx == nil {
		return WalletRefillResult{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	fingerprint := refillFingerprint(offerID, method)
	if replay, found, err := service.store.LoadRefill(scope, key, fingerprint); err != nil || found {
		return replay, found, err
	}
	value, found, err := store.loadRefillIntent(ctx, scope, key, fingerprint)
	if err != nil {
		return WalletRefillResult{}, false, err
	}
	replayed := found
	if !found {
		if _, ok := service.deps.Payment.(paymentCommandLookup); !ok {
			return WalletRefillResult{}, false, ErrPlacementPending
		}
		offer, err := service.deps.Wallet.RefillOffer(wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, offerID)
		if err != nil || !containsString(offer.PaymentMethods, string(method)) || method != payment.MethodRazorpay && method != payment.MethodPaystack {
			return WalletRefillResult{}, false, ErrPaymentMethod
		}
		id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("wallet-refill-intent\x00"+scopeKey(scope)+"\x00"+key)).String()
		value = refillIntent{ID: id, Key: key, Scope: scope, Offer: offer, PointsExpiresAfter: offer.ExpiresAfter, Method: method, Reference: deterministicID("wallet-refill", id), ExpiresAt: service.clock().UTC().Add(15 * time.Minute)}
		value, replayed, err = store.createRefillIntent(ctx, value)
		if err != nil {
			return WalletRefillResult{}, false, err
		}
	}
	if value.State == "CANCELLED" {
		return WalletRefillResult{}, replayed, ErrPlacementCancelled
	}
	value, found, err = store.claimRefillIntent(ctx, value.ID)
	if err != nil {
		return WalletRefillResult{}, replayed, err
	}
	if !found {
		return WalletRefillResult{}, replayed, ErrPlacementPending
	}
	result, state, runErr := service.executeRefillIntent(ctx, value)
	if err := store.finishRefillIntent(ctx, value, state); err != nil {
		return WalletRefillResult{}, replayed, ErrPlacementPending
	}
	return result, replayed, runErr
}
func (service *Service) executeRefillIntent(ctx context.Context, value refillIntent) (WalletRefillResult, string, error) {
	lookup, ok := service.deps.Payment.(paymentCommandLookup)
	if !ok {
		return WalletRefillResult{}, "ACTIVE", ErrPlacementPending
	}
	scope := payment.Scope{TenantID: value.Scope.TenantID, Country: value.Scope.Country, CustomerID: value.Scope.CustomerID}
	paid, found, err := lookup.FindPaymentByCommand(ctx, scope, refillPaymentKey(value))
	if err != nil {
		return WalletRefillResult{}, "ACTIVE", ErrPlacementPending
	}
	if !found {
		if !service.clock().UTC().Before(value.ExpiresAt) {
			return WalletRefillResult{}, "CANCELLED", ErrPlacementCancelled
		}
		payer := payment.Payer{}
		if service.deps.Payers != nil {
			payer, err = service.deps.Payers.ResolvePayer(ctx, value.Scope)
			if err != nil {
				return WalletRefillResult{}, "ACTIVE", ErrPlacementPending
			}
		} else if value.Method == payment.MethodPaystack {
			return WalletRefillResult{}, "ACTIVE", ErrPlacementPending
		}
		if !service.clock().UTC().Before(value.ExpiresAt) {
			return WalletRefillResult{}, "CANCELLED", ErrPlacementCancelled
		}
		paymentCtx, paymentCancel := context.WithTimeout(ctx, value.ExpiresAt.Sub(service.clock().UTC()))
		paid, _, err = payment.CreateHostedBefore(paymentCtx, service.deps.Payment, scope, refillPaymentKey(value), value.Reference, value.Method, payment.Money{AmountMinor: value.Offer.Price.AmountMinor, Currency: value.Offer.Price.Currency}, payer, value.ExpiresAt)
		paymentCancel()
		if err != nil {
			return WalletRefillResult{}, "ACTIVE", ErrPlacementPending
		}
	}
	if paid.OrderReference != value.Reference || paid.Method != value.Method || paid.Amount.AmountMinor != value.Offer.Price.AmountMinor || paid.Amount.Currency != value.Offer.Price.Currency {
		return WalletRefillResult{}, "ACTIVE", payment.ErrReconciliation
	}
	result := WalletRefillResult{Offer: value.Offer, Payment: paid}
	result, _, err = service.store.SaveRefill(value.Scope, value.Key, refillFingerprint(value.Offer.ID, value.Method), result, refillProcess{scope: value.Scope, offer: value.Offer})
	if err != nil {
		return WalletRefillResult{}, "ACTIVE", ErrPlacementPending
	}
	if paid.Status == payment.StatusCaptured || paid.Status == payment.StatusReconciled {
		if _, _, err = service.FinalizeProviderWalletRefill(paid.ID); err != nil {
			if errors.Is(err, ErrPlacementCancelled) {
				return result, "CANCELLED", err
			}
			return WalletRefillResult{}, "ACTIVE", ErrPlacementPending
		}
	}
	if paid.Status == payment.StatusRefundRequested || paid.Status == payment.StatusRefundSubmitted || paid.Status == payment.StatusRefundFailed {
		return result, "ACTIVE", ErrPlacementPending
	}
	if paid.Status == payment.StatusRefunded {
		return result, "CANCELLED", ErrPlacementCancelled
	}
	return result, "COMPLETED", nil
}

// RecoverRefillIntents binds paid top-ups to their frozen authorized points even
// if the process died before saving the checkout receipt. It never initializes
// a new payment after the short authorization deadline.
func (service *Service) RecoverRefillIntents(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	store, ok := service.store.(refillIntentStore)
	if !ok {
		return 0, nil
	}
	count := 0
	var failure error
	for range limit {
		value, found, err := store.claimRefillIntent(ctx, "")
		if err != nil {
			return count, err
		}
		if !found {
			break
		}
		attempt, cancel := context.WithTimeout(ctx, 45*time.Second)
		_, state, err := service.executeRefillIntent(attempt, value)
		cancel()
		if finishErr := store.finishRefillIntent(ctx, value, state); finishErr != nil {
			return count, finishErr
		}
		if state != "ACTIVE" {
			count++
		} else if err != nil {
			failure = ErrPlacementPending
		}
	}
	return count, failure
}

func scanRefillIntent(row pgx.Row, fingerprint string) (refillIntent, bool, error) {
	var value refillIntent
	var payload []byte
	var stored string
	err := row.Scan(&payload, &value.State, &value.Token, &value.Attempts, &stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return value, false, nil
	}
	if err != nil {
		return value, false, err
	}
	if json.Unmarshal(payload, &value) != nil {
		return value, false, ErrInvalidRequest
	}
	value.Offer.ExpiresAfter = value.PointsExpiresAfter
	if stored != checkoutFingerprint(refillFingerprint(value.Offer.ID, value.Method)) || fingerprint != "" && stored != checkoutFingerprint(fingerprint) {
		return value, false, ErrIdempotencyConflict
	}
	return value, true, nil
}
func (store *PostgresStore) loadRefillIntent(ctx context.Context, scope Scope, key, fingerprint string) (refillIntent, bool, error) {
	return scanRefillIntent(store.pool.QueryRow(ctx, `SELECT authorized_terms,state,COALESCE(lease_token::text,''),attempts,request_fingerprint FROM commerce.wallet_refill_intents WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, scope.TenantID, scope.Country, scope.CustomerID, key), fingerprint)
}
func (store *PostgresStore) createRefillIntent(ctx context.Context, value refillIntent) (refillIntent, bool, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return value, false, err
	}
	now := store.clock().UTC()
	result, err := store.pool.Exec(ctx, `INSERT INTO commerce.wallet_refill_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,authorized_terms,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$8,$8) ON CONFLICT(tenant_id,country,customer_identity_id,idempotency_key) DO NOTHING`, value.ID, value.Scope.TenantID, value.Scope.Country, value.Scope.CustomerID, value.Key, checkoutFingerprint(refillFingerprint(value.Offer.ID, value.Method)), payload, now)
	if err != nil {
		return value, false, err
	}
	saved, found, err := store.loadRefillIntent(ctx, value.Scope, value.Key, refillFingerprint(value.Offer.ID, value.Method))
	if err == nil && !found {
		err = ErrPlacementPending
	}
	return saved, result.RowsAffected() == 0, err
}
func (store *PostgresStore) claimRefillIntent(ctx context.Context, id string) (refillIntent, bool, error) {
	now, token := store.clock().UTC(), uuid.NewString()
	return scanRefillIntent(store.pool.QueryRow(ctx, `WITH due AS(SELECT id FROM commerce.wallet_refill_intents WHERE state='ACTIVE' AND (lease_until IS NULL OR lease_until<=$1) AND (($2<>'' AND id::text=$2) OR ($2='' AND next_attempt_at<=$1)) ORDER BY next_attempt_at,id LIMIT 1 FOR UPDATE SKIP LOCKED) UPDATE commerce.wallet_refill_intents i SET lease_token=$3,lease_until=$4,attempts=attempts+1,updated_at=$1 FROM due WHERE i.id=due.id RETURNING authorized_terms,state,lease_token::text,attempts,request_fingerprint`, now, id, token, now.Add(2*time.Minute)), "")
}
func (store *PostgresStore) finishRefillIntent(ctx context.Context, value refillIntent, state string) error {
	var next any
	if state == "ACTIVE" {
		next = store.clock().UTC().Add(time.Second * time.Duration(1<<min(value.Attempts, 8)))
	}
	result, err := store.pool.Exec(ctx, `UPDATE commerce.wallet_refill_intents SET state=$1,next_attempt_at=$2,lease_until=NULL,lease_token=NULL,updated_at=$3 WHERE id=$4 AND lease_token=$5`, state, next, store.clock().UTC(), value.ID, value.Token)
	if err == nil && result.RowsAffected() != 1 {
		return ErrPlacementPending
	}
	return err
}
