package food

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

var (
	ErrPlacementPending   = errors.New("food placement recovery pending; retry the same command")
	ErrPlacementCancelled = errors.New("food placement authorization ended")
)

type foodPaymentLookup interface {
	FindPaymentByCommand(context.Context, pay.Scope, string) (pay.Payment, bool, error)
}
type foodPointsBefore interface {
	RedeemBefore(context.Context, wallet.Scope, string, string, int64, time.Time) (wallet.LedgerEntry, bool, error)
}

type foodDebitLookup interface {
	FindDebitByCommand(context.Context, wallet.Scope, string) (wallet.LedgerEntry, bool, error)
}
type foodPlaceTerms struct {
	Tender                                              *purchasetender.Plan    `json:"Tender,omitempty"`
	Supplier                                            *supplierterms.Snapshot `json:"Supplier,omitempty"`
	ID, Key, Fingerprint, TenantID, Country, CustomerID string
	Cart                                                Cart
	Method                                              pay.Method
	WalletPoints                                        int64
	AcceptanceTTL                                       time.Duration
	ExpiresAt, CreatedAt                                time.Time
}
type foodPlaceProgress struct {
	PaymentID, WalletDebitID string
	Cash                     purchasetender.CashProgress `json:"Cash,omitempty"`
}
type foodPlaceIntent struct {
	Terms        foodPlaceTerms
	Progress     foodPlaceProgress
	Token, State string
	Attempts     int
}

func foodPlaceKey(t foodPlaceTerms, step string) string { return "food-place-" + step + "-" + t.ID }
func foodPlaceActor(t foodPlaceTerms) Actor {
	return Actor{TenantID: t.TenantID, Country: t.Country, Subject: t.CustomerID, Roles: []string{"CUSTOMER"}}
}

func (service *PostgresService) CreateOrder(actor Actor, key string, request CreateOrderRequest) (Order, bool, error) {
	// Optional recovery authority keeps existing in-memory test boundaries
	// compatible. Production payment services implement the read-only lookup.
	if _, ok := service.payments.(foodPaymentLookup); !ok {
		return service.createOrderLegacy(actor, key, request)
	}
	method := pay.Method(request.PaymentMethod)
	if !postgresFoodActor(actor) || !hasRole(actor, "CUSTOMER") || !validKey(key) || !postgresFoodUUID(request.CartID) || request.WalletPoints < 0 || request.CashWalletMinor < 0 || request.CartRevision < 0 || (method != pay.MethodWallet && method != pay.MethodRazorpay && method != pay.MethodPaystack) {
		return Order{}, false, ErrInvalidRequest
	}
	if method == pay.MethodWallet && service.cash == nil {
		if _, ok := service.wallet.(foodDebitLookup); !ok {
			return Order{}, false, pay.ErrProviderUnavailable
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	intent, replayed, receipt, err := service.authorizeFoodPlace(ctx, actor, key, request)
	if err != nil {
		return Order{}, false, err
	}
	if receipt != nil {
		return *receipt, true, nil
	}
	if intent.State == "CANCELLED" {
		return Order{}, true, ErrPlacementCancelled
	}
	claimed, found, err := service.claimFoodPlace(ctx, intent.Terms.ID)
	if err != nil {
		return Order{}, replayed, err
	}
	if !found {
		return Order{}, replayed, ErrPlacementPending
	}
	value, state, err := service.executeFoodPlace(ctx, &claimed)
	if finishErr := service.finishFoodPlace(ctx, claimed, state); finishErr != nil {
		return Order{}, replayed, ErrPlacementPending
	}
	return value, replayed, err
}

func (service *PostgresService) authorizeFoodPlace(ctx context.Context, actor Actor, key string, request CreateOrderRequest) (foodPlaceIntent, bool, *Order, error) {
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return foodPlaceIntent{}, false, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, actor.TenantID+":"+actor.Country+":"+actor.Subject+":food-place:"+key); err != nil {
		return foodPlaceIntent{}, false, nil, err
	}
	fingerprint := digest(request)
	var replay Order
	if found, err := loadFoodReplay(ctx, tx, actor, "order", key, fingerprint, &replay); err != nil {
		return foodPlaceIntent{}, false, nil, err
	} else if found {
		replay.tenantID, replay.country = actor.TenantID, actor.Country
		return foodPlaceIntent{}, true, &replay, nil
	}
	intent, found, err := scanFoodPlace(tx.QueryRow(ctx, `SELECT authorized_terms,progress,state,COALESCE(lease_token::text,''),attempts FROM food.place_intents WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, actor.TenantID, actor.Country, actor.Subject, key))
	if err != nil {
		return intent, false, nil, err
	}
	if found {
		if intent.Terms.Fingerprint != fingerprint {
			return intent, false, nil, ErrIdempotencyConflict
		}
		return intent, true, nil, nil
	}
	cart, err := loadCart(ctx, tx, request.CartID, true)
	if errors.Is(err, pgx.ErrNoRows) {
		return intent, false, nil, ErrNotFound
	}
	if err != nil {
		return intent, false, nil, err
	}
	if cart.CustomerID != actor.Subject || cart.tenantID != actor.TenantID || cart.country != actor.Country {
		return intent, false, nil, ErrForbidden
	}
	// A food cart can create only one source order. Reserve that same boundary
	// before money, including when a caller retries using a different key.
	var claimedCart bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM food.place_intents WHERE cart_id=$1) OR EXISTS(SELECT 1 FROM food.orders WHERE source_cart_id=$1)`, cart.ID).Scan(&claimedCart); err != nil {
		return intent, false, nil, err
	}
	if claimedCart {
		return intent, false, nil, ErrConflict
	}
	now := service.Now()
	if !cart.ExpiresAt.After(now) {
		// The scoped locked cart has no source claim, so this is a definitive
		// unspent authorization end rather than an unknown competing request.
		return intent, false, nil, ErrPlacementCancelled
	}
	restaurant, err := loadRestaurant(ctx, tx, cart.Restaurant.ID, actor.TenantID, actor.Country, true)
	if err != nil {
		return intent, false, nil, err
	}
	if !restaurant.Verified || !restaurant.Open || !beforeCutoff(now, restaurant.AcceptUntilMinute) {
		return intent, false, nil, ErrRestaurantClosed
	}
	if err = service.authorizeParticipants(ctx, tx, actor.TenantID, actor.Country, actor.Subject, restaurant.OwnerID); err != nil {
		return intent, false, nil, err
	}
	policy, err := loadFoodPolicy(ctx, tx, actor.TenantID, actor.Country)
	if err != nil {
		return intent, false, nil, err
	}
	if policy.walletPointValueMinor < 1 || len(cart.Lines) == 0 || cart.Total.AmountMinor < 0 {
		return intent, false, nil, ErrInvalidRequest
	}
	points := cart.Total.AmountMinor / policy.walletPointValueMinor
	if cart.Total.AmountMinor%policy.walletPointValueMinor != 0 {
		points++
	}
	id := foodUUID("order", actor.TenantID+":"+actor.Country+":"+actor.Subject+":"+key)
	intent = foodPlaceIntent{Terms: foodPlaceTerms{ID: id, Key: key, Fingerprint: fingerprint, TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject, Cart: cart, Method: pay.Method(request.PaymentMethod), WalletPoints: points, AcceptanceTTL: policy.acceptanceTTL, ExpiresAt: cart.ExpiresAt, CreatedAt: now}, State: "ACTIVE"}
	if service.supplierTerms != nil {
		terms, termErr := service.supplierTerms.AuthorizeInTransaction(ctx, tx, supplierterms.Request{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject, SourceKind: "FOOD", SourceID: id, PayeeID: restaurant.OwnerID, Currency: cart.Subtotal.Currency, GrossMinor: cart.Subtotal.AmountMinor})
		if termErr != nil {
			return intent, false, nil, termErr
		}
		intent.Terms.Supplier = &terms
	}
	// An unpaired rollout exposes bank-only checkout. New full-points requests
	// must not bypass the governed redemption cap via the historical shape.
	// Existing durable intents were returned above and keep purchased terms.
	if service.cash == nil && intent.Terms.Supplier != nil && pay.Method(request.PaymentMethod) == pay.MethodWallet {
		return intent, false, nil, purchasetender.ErrPointsUnavailable
	}
	if service.cash != nil {
		if intent.Terms.Supplier == nil {
			return intent, false, nil, supplierterms.ErrUnavailable
		}
		if err = service.foodTenderReadyOn(ctx, tx); err != nil {
			return intent, false, nil, err
		}
		requestedPoints := request.WalletPoints
		// An old-shaped request is still a NEW authorization. It cannot turn
		// WALLET into an escape hatch around the purchased tier redemption cap.
		if pay.Method(request.PaymentMethod) == pay.MethodWallet && !hasFoodTenderRequest(request) {
			requestedPoints = points
		}
		plan, planErr := foodTenderPlan(cart, *intent.Terms.Supplier, policy.walletPointValueMinor, requestedPoints, request.CashWalletMinor, pay.Method(request.PaymentMethod))
		if planErr != nil {
			if request.TenderFingerprint != "" {
				// No intent exists yet. Previously reviewed terms which no
				// longer form a valid plan need fresh consent, not recovery.
				return intent, false, nil, fmt.Errorf("%w: %w", ErrTenderChanged, planErr)
			}
			return intent, false, nil, planErr
		}
		if requestedPoints > 0 || request.CashWalletMinor > 0 || request.TenderFingerprint != "" {
			review, reviewErr := foodTenderReview(cart, *intent.Terms.Supplier, plan)
			if reviewErr != nil {
				return intent, false, nil, reviewErr
			}
			if request.CartRevision != cart.Revision || request.TenderFingerprint != review.Fingerprint {
				return intent, false, nil, ErrTenderChanged
			}
		}
		if requestedPoints > 0 {
			if _, ok := service.wallet.(foodDebitLookup); !ok {
				return intent, false, nil, pay.ErrProviderUnavailable
			}
			if _, ok := service.wallet.(foodPointsBefore); !ok {
				return intent, false, nil, pay.ErrProviderUnavailable
			}
		}
		intent.Terms.Tender, intent.Terms.WalletPoints = &plan, requestedPoints
	} else if hasFoodTenderRequest(request) {
		return intent, false, nil, pay.ErrProviderUnavailable
	}
	payload, err := json.Marshal(intent.Terms)
	if err != nil {
		return intent, false, nil, err
	}
	if service.newActivity {
		if err = service.authorizeParticipants(ctx, tx, actor.TenantID, actor.Country, actor.Subject, restaurant.OwnerID); err != nil {
			return intent, false, nil, err
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO food.place_intents(id,tenant_id,country,customer_identity_id,cart_id,idempotency_key,request_fingerprint,authorized_terms,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$9,$9)`, id, actor.TenantID, actor.Country, actor.Subject, cart.ID, key, fingerprint, payload, now); err != nil {
		return intent, false, nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return intent, false, nil, err
	}
	return intent, false, nil, nil
}
func scanFoodPlace(row pgx.Row) (foodPlaceIntent, bool, error) {
	var v foodPlaceIntent
	var terms, progress []byte
	err := row.Scan(&terms, &progress, &v.State, &v.Token, &v.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, false, nil
	}
	if err != nil {
		return v, false, err
	}
	if json.Unmarshal(terms, &v.Terms) != nil || json.Unmarshal(progress, &v.Progress) != nil {
		return v, false, ErrInvalidRequest
	}
	return v, true, nil
}
func (service *PostgresService) claimFoodPlace(ctx context.Context, id string) (foodPlaceIntent, bool, error) {
	now, token := service.Now(), uuid.NewString()
	return scanFoodPlace(service.pool.QueryRow(ctx, `WITH due AS(SELECT id FROM food.place_intents WHERE state='ACTIVE' AND (lease_until IS NULL OR lease_until<=$1) AND (($2<>'' AND id::text=$2) OR ($2='' AND next_attempt_at<=$1)) ORDER BY next_attempt_at,id LIMIT 1 FOR UPDATE SKIP LOCKED) UPDATE food.place_intents i SET lease_token=$3,lease_until=$4,attempts=attempts+1,updated_at=$1 FROM due WHERE i.id=due.id RETURNING authorized_terms,progress,state,lease_token::text,attempts`, now, id, token, now.Add(2*time.Minute)))
}
func (service *PostgresService) saveFoodPlaceProgress(ctx context.Context, v foodPlaceIntent) error {
	payload, err := json.Marshal(v.Progress)
	if err != nil {
		return err
	}
	result, err := service.pool.Exec(ctx, `UPDATE food.place_intents SET progress=$1,updated_at=$2 WHERE id=$3 AND state='ACTIVE' AND lease_token=$4 AND lease_until>$2`, payload, service.Now(), v.Terms.ID, v.Token)
	if err == nil && result.RowsAffected() != 1 {
		return ErrPlacementPending
	}
	return err
}
func (service *PostgresService) finishFoodPlace(ctx context.Context, v foodPlaceIntent, state string) error {
	if state != "ACTIVE" && state != "COMPLETED" && state != "CANCELLED" {
		return ErrInvalidRequest
	}
	var next any
	if state == "ACTIVE" {
		next = service.Now().Add(time.Second * time.Duration(1<<min(v.Attempts, 8)))
	}
	result, err := service.pool.Exec(ctx, `UPDATE food.place_intents SET state=$1,next_attempt_at=$2,lease_token=NULL,lease_until=NULL,updated_at=$3 WHERE id=$4 AND state='ACTIVE' AND lease_token=$5`, state, next, service.Now(), v.Terms.ID, v.Token)
	if err == nil && result.RowsAffected() != 1 {
		return ErrPlacementPending
	}
	return err
}

func (service *PostgresService) RecoverPlaceIntents(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	if _, ok := service.payments.(foodPaymentLookup); !ok {
		return 0, nil
	}
	count := 0
	var failure error
	for range limit {
		v, found, err := service.claimFoodPlace(ctx, "")
		if err != nil {
			return count, err
		}
		if !found {
			break
		}
		attempt, cancel := context.WithTimeout(ctx, 45*time.Second)
		_, state, runErr := service.executeFoodPlace(attempt, &v)
		cancel()
		if err = service.finishFoodPlace(ctx, v, state); err != nil {
			return count, err
		}
		if state != "ACTIVE" {
			count++
		} else if runErr != nil {
			failure = ErrPlacementPending
		}
	}
	return count, failure
}

func (service *PostgresService) executeFoodPlace(ctx context.Context, intent *foodPlaceIntent) (Order, string, error) {
	pending := func(err error) (Order, string, error) {
		return Order{}, "ACTIVE", fmt.Errorf("%w: %w", ErrPlacementPending, err)
	}
	t := intent.Terms
	expectedAmount := pay.Money{AmountMinor: t.Cart.Total.AmountMinor, Currency: t.Cart.Total.Currency}
	needsPoints := t.Method == pay.MethodWallet
	if t.Tender != nil {
		if t.Tender.Validate() != nil || t.Tender.Gross != expectedAmount || t.Tender.WalletPoints != t.WalletPoints || t.Tender.PaymentMethod != t.Method {
			return pending(pay.ErrReconciliation)
		}
		expectedAmount, needsPoints = t.Tender.ExternalDue, t.WalletPoints > 0
	}
	actor := foodPlaceActor(t)
	payScope := pay.Scope{TenantID: t.TenantID, Country: t.Country, CustomerID: t.CustomerID}
	walletScope := wallet.Scope{TenantID: t.TenantID, Country: t.Country, CustomerID: t.CustomerID}
	lookup, ok := service.payments.(foodPaymentLookup)
	if !ok {
		return pending(pay.ErrProviderUnavailable)
	}
	actual, paid, err := lookup.FindPaymentByCommand(ctx, payScope, foodPlaceKey(t, "payment"))
	if err != nil {
		return pending(err)
	}
	if paid && (actual.ID == "" || actual.OrderReference != t.ID || actual.Method != t.Method || actual.Amount != expectedAmount) {
		return pending(pay.ErrReconciliation)
	}
	var debit wallet.LedgerEntry
	debited := false
	if needsPoints {
		lookup, ok := service.wallet.(foodDebitLookup)
		if !ok {
			return pending(pay.ErrProviderUnavailable)
		}
		debit, debited, err = lookup.FindDebitByCommand(ctx, walletScope, foodPlaceKey(t, "wallet"))
		if err != nil {
			return pending(err)
		}
		if debited && (debit.Type != wallet.EntryDebit || debit.SourceReference != t.ID || debit.DeltaPoints != -t.WalletPoints) {
			return pending(pay.ErrReconciliation)
		}
	}
	if (intent.Progress.PaymentID != "" && (!paid || intent.Progress.PaymentID != actual.ID)) || (intent.Progress.WalletDebitID != "" && (!debited || intent.Progress.WalletDebitID != debit.ID)) {
		return pending(ErrConflict)
	}
	if paid {
		intent.Progress.PaymentID = actual.ID
	}
	if debited {
		intent.Progress.WalletDebitID = debit.ID
	}
	if err = service.saveFoodPlaceProgress(ctx, *intent); err != nil {
		return pending(err)
	}
	if !paid && !service.Now().Before(t.ExpiresAt) {
		if debited {
			_, _, err = service.wallet.ReverseDebit(walletScope, foodPlaceKey(t, "wallet-reverse"), debit.ID, t.ID)
			if err != nil && !errors.Is(err, wallet.ErrAlreadyReversed) {
				return pending(err)
			}
		}
		if t.Tender != nil && t.Tender.CashWalletApplied.AmountMinor > 0 {
			if err = foodCashPurchase(t).Cancel(ctx, service.cash, intent.Progress.Cash); err != nil {
				return pending(err)
			}
		}
		return Order{}, "CANCELLED", ErrPlacementCancelled
	}
	if !paid && needsPoints && !debited {
		if err = ctx.Err(); err != nil {
			return pending(err)
		}
		if t.Tender != nil {
			before, ok := service.wallet.(foodPointsBefore)
			if !ok {
				return pending(pay.ErrProviderUnavailable)
			}
			debit, _, err = before.RedeemBefore(ctx, walletScope, foodPlaceKey(t, "wallet"), t.ID, t.WalletPoints, t.ExpiresAt)
		} else {
			// Historical already-authorized purchases keep their original path.
			debit, _, err = service.wallet.Redeem(walletScope, foodPlaceKey(t, "wallet"), t.ID, t.WalletPoints)
		}
		if err != nil {
			return pending(err)
		}
		debited = true
		intent.Progress.WalletDebitID = debit.ID
		if err = service.saveFoodPlaceProgress(ctx, *intent); err != nil {
			return pending(err)
		}
	}
	if paid && needsPoints && !debited {
		return pending(pay.ErrReconciliation)
	}
	if t.Tender != nil && t.Tender.CashWalletApplied.AmountMinor > 0 {
		if paid && intent.Progress.Cash.DebitID == "" {
			return pending(pay.ErrReconciliation)
		}
		if paid && (!service.Now().Before(t.ExpiresAt) || actual.Status == pay.StatusFailedFinal || actual.Status == pay.StatusCancelled || actual.Status == pay.StatusRefunded) {
			err = foodCashPurchase(t).VerifyCommitted(ctx, service.cash, intent.Progress.Cash, false)
		} else {
			err = foodCashPurchase(t).Commit(ctx, service.cash, &intent.Progress.Cash, func() error { return service.saveFoodPlaceProgress(ctx, *intent) })
		}
		if err != nil {
			return pending(err)
		}
	}
	if !paid {
		if !service.Now().Before(t.ExpiresAt) {
			if debited {
				_, _, err = service.wallet.ReverseDebit(walletScope, foodPlaceKey(t, "wallet-reverse"), debit.ID, t.ID)
				if err != nil && !errors.Is(err, wallet.ErrAlreadyReversed) {
					return pending(err)
				}
			}
			if t.Tender != nil && t.Tender.CashWalletApplied.AmountMinor > 0 {
				if err = foodCashPurchase(t).Cancel(ctx, service.cash, intent.Progress.Cash); err != nil {
					return pending(err)
				}
			}
			return Order{}, "CANCELLED", ErrPlacementCancelled
		}
		if err = ctx.Err(); err != nil {
			return pending(err)
		}
		actual, _, err = service.createFoodPaymentBefore(ctx, actor, foodPlaceKey(t, "payment"), t.ID, t.Method, expectedAmount, t.ExpiresAt)
		if err != nil {
			return pending(err)
		}
		if actual.ID == "" || actual.OrderReference != t.ID || actual.Method != t.Method || actual.Amount != expectedAmount {
			return pending(pay.ErrReconciliation)
		}
		intent.Progress.PaymentID = actual.ID
		if err = service.saveFoodPlaceProgress(ctx, *intent); err != nil {
			return pending(err)
		}
	}
	value := Order{ID: t.ID, CustomerID: t.CustomerID, RestaurantID: t.Cart.Restaurant.ID, Revision: 1, Status: StatusPendingPayment, Lines: cloneLines(t.Cart.Lines), Subtotal: t.Cart.Subtotal, DeliveryFee: t.Cart.DeliveryFee, Tax: t.Cart.Tax, Total: t.Cart.Total, Payment: Payment{Method: string(t.Method), Status: string(actual.Status), Reference: actual.ID, ClientHandoff: actual.ClientHandoff}, PostalCode: t.Cart.PostalCode, PricingVersion: t.Cart.PricingVersion, AcceptBy: service.Now().Add(t.AcceptanceTTL), CreatedAt: t.CreatedAt, UpdatedAt: service.Now(), tenantID: t.TenantID, country: t.Country, walletDebitID: intent.Progress.WalletDebitID, paymentExpiresAt: t.ExpiresAt}
	if err = applyFoodTender(&value, t, intent.Progress); err != nil {
		return pending(err)
	}
	if !service.Now().Before(t.ExpiresAt) || actual.Status == pay.StatusFailedFinal || actual.Status == pay.StatusCancelled || actual.Status == pay.StatusRefunded {
		value.Status = StatusTimedOut
		value.Payment.ClientHandoff = nil
		value.Payment.RefundState = "PENDING"
		value.RejectionReason = "Payment authorization expired before durable order creation"
	} else if foodPaymentCaptured(actual.Status) {
		value.Status = StatusPendingRestaurant
	}
	value.AllowedActions = restaurantActions(value.Status)
	value.Timeline = []OrderEvent{{Status: value.Status, Actor: t.CustomerID, CreatedAt: value.CreatedAt}}
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return pending(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	if err = tx.QueryRow(ctx, `SELECT id::text FROM food.place_intents WHERE id=$1 AND lease_token=$2 AND state='ACTIVE' AND lease_until>$3 FOR UPDATE`, t.ID, intent.Token, service.Now()).Scan(&id); err != nil {
		return pending(err)
	}
	var replay Order
	if found, err := loadFoodReplay(ctx, tx, actor, "order", t.Key, t.Fingerprint, &replay); err != nil {
		return pending(err)
	} else if found {
		replay.tenantID, replay.country = t.TenantID, t.Country
		return replay, "COMPLETED", nil
	}
	if err = insertFoodOrder(ctx, tx, value, t.Cart.ID); err != nil {
		return pending(err)
	}
	if err = appendFoodTimeline(ctx, tx, value.ID, value.Timeline); err != nil {
		return pending(err)
	}
	if err = queueFoodCompensation(ctx, tx, value); err != nil {
		return pending(err)
	}
	if err = storeFoodReplay(ctx, tx, actor, "order", t.Key, t.Fingerprint, value, service.Now()); err != nil {
		return pending(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return pending(err)
	}
	return value, "COMPLETED", nil
}
