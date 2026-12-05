package checkout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

var (
	ErrPlacementPending   = errors.New("checkout placement is being recovered; retry the same command")
	ErrPlacementCancelled = errors.New("checkout placement authorization ended and was cancelled")
)

type reservationCommandLookup interface {
	FindReservationByCommand(context.Context, inventory.Scope, string) (inventory.Reservation, bool, error)
}
type paymentCommandLookup interface {
	FindPaymentByCommand(context.Context, payment.Scope, string) (payment.Payment, bool, error)
}
type debitCommandLookup interface {
	FindDebitByCommand(context.Context, wallet.Scope, string) (wallet.LedgerEntry, bool, error)
}

func placeStep(value placeIntent, stage string) string {
	return deterministicID("place-"+stage, value.ID)
}

func (service *Service) authorizePlaceIntent(ctx context.Context, scope Scope, key, fingerprint, quoteID string, method payment.Method) (placeIntent, error) {
	quoted, found, err := service.store.Quote(scope, quoteID)
	if err != nil {
		return placeIntent{}, err
	}
	if !found || quoted.scope != scope {
		return placeIntent{}, ErrQuoteNotFound
	}
	now := service.clock().UTC()
	if !containsMethod(quoted.PaymentMethods, method) {
		return placeIntent{}, ErrPaymentMethod
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("checkout-place-intent\x00"+scopeKey(scope)+"\x00"+key)).String()
	v := placeIntent{ID: id, Scope: scope, Key: key, Fingerprint: fingerprint, Quote: cloneQuote(quoted), Method: string(method), Reference: deterministicID("checkout", scopeKey(scope)+"\x00"+key)}
	if !now.Before(quoted.ExpiresAt) {
		if quoted.PromotionAuthority != nil {
			return v, ErrPromotionInvalid
		}
		return placeIntent{}, ErrQuoteExpired
	}
	if check, ok := service.store.(interface {
		checkPromotionQuote(context.Context, placeIntent) error
	}); ok && (quoted.PromotionCode != "" || quoted.PromotionAuthority != nil) {
		if err := check.checkPromotionQuote(ctx, v); err != nil {
			return v, err
		}
	}
	if service.deps.RequirePointConsent && quoted.WalletPointsRedeemed > 0 {
		if err := service.pointConsentReady(ctx); err != nil {
			return placeIntent{}, err
		}
	}
	repriced, err := service.calculate(ctx, scope, "place-"+key, QuoteRequest{CartRevision: quoted.CartRevision, AddressID: quoted.Address.ID, DeliverySlot: quoted.Delivery.ID, PromotionCode: quoted.PromotionCode, WalletPoints: quoted.WalletPointsRedeemed, CashWalletMinor: quoteCash(quoted), FulfillmentMode: quoted.FulfillmentMode})
	if errors.Is(err, ErrPromotionInvalid) && quoted.PromotionCode != "" {
		return v, ErrPromotionInvalid
	}
	if err == nil && quoted.PromotionCode != "" && promotionQuoteFingerprint(repriced) != promotionQuoteFingerprint(quoted) {
		return v, ErrPromotionInvalid
	}
	if err != nil || quoteValueFingerprint(repriced) != quoteValueFingerprint(quoted) {
		return placeIntent{}, ErrQuoteStale
	}
	configuration, err := service.configurationFor(ctx, scope)
	if err != nil {
		return placeIntent{}, err
	}
	policy, found := pricingPolicy(configuration, scope.Country)
	if !found || policy.Version != quoted.PricingPolicyVersion {
		return placeIntent{}, ErrQuoteStale
	}
	if !validQuoteGeography(scope, quoted) || !validQuoteQCommerce(scope, quoted) {
		return placeIntent{}, ErrCommercialTerms
	}
	if len(quoted.Items) == 0 || len(quoted.LineCommercialTerms) != len(quoted.Items) {
		return placeIntent{}, ErrInvalidRequest
	}
	if len(service.orderSnapshot(quoted, "", payment.Payment{}, policy).Lines) != len(quoted.Items) {
		return placeIntent{}, ErrInvalidRequest
	}
	v.Policy = policy
	v.ReservationExpiresAt = now.Add(policy.ReservationTTL)
	if quoteCash(quoted) > 0 {
		v.CashAuthorizationVersion = cashPurchaseDeadlineVersion
	}
	if service.deps.RequirePointConsent && quoted.WalletPointsRedeemed > 0 {
		v.PointAuthorizationVersion = pointPurchaseDeadlineVersion
	}
	return v, nil
}

func (service *Service) placeDurably(ctx context.Context, store placeIntentStore, scope Scope, key, fingerprint, quoteID string, method payment.Method) (PlaceResult, bool, error) {
	if ctx == nil {
		return PlaceResult{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	value, found, err := store.loadPlaceIntent(ctx, scope, key, fingerprint)
	if err != nil {
		return PlaceResult{}, false, err
	}
	replayed := found
	if !found {
		// Fail before accepting an intent if an authority cannot safely recover a
		// lost acknowledgement. Production authorities provide all four lookups.
		if !service.placeAuthoritiesReady() {
			return PlaceResult{}, false, ErrPlacementPending
		}
		value, err = service.authorizePlaceIntent(ctx, scope, key, fingerprint, quoteID, method)
		if err != nil {
			// The winning request may already have spent the quoted tender. A
			// concurrent retry of its same command must recover that accepted
			// authorization, not re-price against the now-reduced wallet balance.
			originalErr := err
			previous, accepted, loadErr := store.loadPlaceIntent(ctx, scope, key, fingerprint)
			if loadErr != nil {
				return PlaceResult{}, false, loadErr
			}
			if !accepted {
				refuser, supports := store.(interface {
					rejectPromotionCommand(context.Context, placeIntent) (placeIntent, bool, error)
				})
				if !supports || !errors.Is(originalErr, ErrPromotionInvalid) || value.ID == "" {
					return PlaceResult{}, false, originalErr
				}
				value, replayed, err = refuser.rejectPromotionCommand(ctx, value)
				if err != nil {
					return PlaceResult{}, false, err
				}
			} else {
				value = previous
				replayed = true
			}
		} else {
			value, replayed, err = store.createPlaceIntent(ctx, value)
			if err != nil {
				return PlaceResult{}, false, err
			}
		}
	}
	if value.State == "CANCELLED" {
		return PlaceResult{}, replayed, ErrPlacementCancelled
	}
	claimed, claimedOK, err := store.claimPlaceIntent(ctx, value.ID)
	if err != nil {
		return PlaceResult{}, replayed, err
	}
	if !claimedOK {
		return PlaceResult{}, replayed, ErrPlacementPending
	}
	result, state, err := service.executePlaceIntent(ctx, store, &claimed)
	finishErr := store.finishPlaceIntent(ctx, claimed, state)
	if finishErr != nil {
		return PlaceResult{}, replayed, ErrPlacementPending
	}
	if err != nil {
		return PlaceResult{}, replayed, err
	}
	return result, replayed, nil
}
func (service *Service) placeAuthoritiesReady() bool {
	_, a := service.deps.Inventory.(reservationCommandLookup)
	_, b := service.deps.Payment.(paymentCommandLookup)
	_, c := service.deps.Wallet.(debitCommandLookup)
	_, d := service.deps.Orders.(order.StagedOrders)
	return a && b && c && d
}

// RecoverPlaceIntents resumes only newly authorized durable placements. It
// never re-quotes a changed cart or creates a charge after authorization expiry.
func (service *Service) RecoverPlaceIntents(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	store, ok := service.store.(placeIntentStore)
	if !ok {
		return 0, nil
	}
	count := 0
	var failure error
	for range limit {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		value, found, err := store.claimNextPlaceIntent(ctx)
		if err != nil {
			return count, err
		}
		if !found {
			break
		}
		attemptCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		_, state, runErr := service.executePlaceIntent(attemptCtx, store, &value)
		cancel()
		if err = store.finishPlaceIntent(ctx, value, state); err != nil {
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

func (service *Service) executePlaceIntent(ctx context.Context, store placeIntentStore, intent *placeIntent) (PlaceResult, string, error) {
	active := func(err error) (PlaceResult, string, error) {
		return PlaceResult{}, "ACTIVE", fmt.Errorf("%w: %w", ErrPlacementPending, err)
	}
	if !service.placeAuthoritiesReady() {
		return active(ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return active(err)
	}
	if replay, found, err := service.store.LoadPlace(intent.Scope, intent.Key, intent.Fingerprint); err != nil {
		return active(err)
	} else if found {
		return replay, "COMPLETED", nil
	}
	if intent.Quote.scope != intent.Scope || intent.Fingerprint != intent.Quote.ID+"\x00"+intent.Method || len(intent.Quote.Items) == 0 || len(intent.Quote.LineCommercialTerms) != len(intent.Quote.Items) {
		return active(ErrInvalidRequest)
	}
	if intent.PointAuthorizationVersion != "" && intent.PointAuthorizationVersion != pointPurchaseDeadlineVersion {
		return active(payment.ErrReconciliation)
	}
	stockScope := inventory.Scope{TenantID: intent.Scope.TenantID, Country: intent.Scope.Country}
	walletScope := wallet.Scope{TenantID: intent.Scope.TenantID, Country: intent.Scope.Country, CustomerID: intent.Scope.CustomerID}
	payScope := payment.Scope{TenantID: intent.Scope.TenantID, Country: intent.Scope.Country, CustomerID: intent.Scope.CustomerID}
	orders := service.deps.Orders.(order.StagedOrders)
	var cashReservation walletcash.Reservation
	var cashDebit *walletcash.Entry
	cashFound := false
	var err error
	if intent.Quote.CashWalletApplied != nil {
		if quoteCash(intent.Quote) < 1 || intent.Quote.CashWalletApplied.Currency != intent.Quote.Total.Currency || service.deps.CashWallet == nil {
			return active(payment.ErrReconciliation)
		}
		cashReservation, cashDebit, cashFound, err = service.deps.CashWallet.LookupPurchase(ctx, cashScope(intent.Scope), cashSource(intent.Reference))
		if err != nil {
			return active(err)
		}
		if cashFound && cashReservation.Amount != (payment.Money{AmountMinor: quoteCash(intent.Quote), Currency: intent.Quote.Total.Currency}) {
			return active(payment.ErrReconciliation)
		}
		if cashFound && intent.CashAuthorizationVersion != "" && (intent.CashAuthorizationVersion != cashPurchaseDeadlineVersion || cashReservation.AuthorizedUntil == nil || !cashReservation.AuthorizedUntil.Equal(intent.Quote.ExpiresAt.UTC().Truncate(time.Microsecond))) {
			return active(payment.ErrReconciliation)
		}
		if intent.Progress.CashReservationID != "" && (!cashFound || cashReservation.ID != intent.Progress.CashReservationID) || intent.Progress.CashDebitID != "" && (cashDebit == nil || cashDebit.ID != intent.Progress.CashDebitID) {
			return active(payment.ErrReconciliation)
		}
		if cashFound {
			intent.Progress.CashReservationID = cashReservation.ID
		}
		if cashDebit != nil {
			intent.Progress.CashDebitID = cashDebit.ID
		}
	}
	reservation, reserved, err := service.deps.Inventory.(reservationCommandLookup).FindReservationByCommand(ctx, stockScope, placeStep(*intent, "stock"))
	if err != nil {
		return active(err)
	}
	debit, debited, err := service.deps.Wallet.(debitCommandLookup).FindDebitByCommand(ctx, walletScope, placeStep(*intent, "wallet"))
	if err != nil {
		return active(err)
	}
	pay, paid, err := service.deps.Payment.(paymentCommandLookup).FindPaymentByCommand(ctx, payScope, placeStep(*intent, "payment"))
	if err != nil {
		return active(err)
	}
	current, created, err := orders.FindByCreationCommand(orderScope(intent.Scope), placeStep(*intent, "order"))
	if err != nil {
		return active(err)
	}
	lines := make([]inventory.Line, 0, len(intent.Quote.Items))
	for _, line := range intent.Quote.Items {
		lines = append(lines, inventory.Line{VariantID: line.VariantID, Quantity: line.Quantity})
	}
	if reserved && (!reservationMatchesQCommerce(intent.Quote, reservation) || reservation.OrderReference != intent.Reference || !samePlaceStockLines(reservation.Lines, lines) || !reservation.ExpiresAt.Equal(intent.ReservationExpiresAt)) {
		return active(ErrIdempotencyConflict)
	}
	if debited && (debit.Type != wallet.EntryDebit || debit.DeltaPoints != -intent.Quote.WalletPointsRedeemed || debit.SourceReference != intent.Reference) {
		return active(ErrIdempotencyConflict)
	}
	if paid && (pay.Method != payment.Method(intent.Method) || pay.OrderReference != intent.Reference || pay.Amount.AmountMinor != intent.Quote.Total.AmountMinor || pay.Amount.Currency != intent.Quote.Total.Currency) {
		return active(ErrIdempotencyConflict)
	}
	if paid && quoteCash(intent.Quote) > 0 && (cashDebit == nil || cashReservation.RefundedMinor > 0) {
		return active(payment.ErrReconciliation)
	}
	if created && quoteCash(intent.Quote) > 0 && (current.Snapshot.CashTender == nil || cashDebit == nil || current.Snapshot.CashTender.DebitID != cashDebit.ID || current.Snapshot.CashTender.Amount.AmountMinor != quoteCash(intent.Quote)) {
		return active(payment.ErrReconciliation)
	}
	if created && (!paid || !reserved || current.Snapshot.PaymentID != pay.ID || current.Snapshot.ReservationID != reservation.ID || current.Snapshot.CheckoutReference != intent.Reference) {
		return active(ErrIdempotencyConflict)
	}
	if (intent.Progress.ReservationID != "" && (!reserved || intent.Progress.ReservationID != reservation.ID)) || (intent.Progress.WalletDebitID != "" && (!debited || intent.Progress.WalletDebitID != debit.ID)) || (intent.Progress.PaymentID != "" && (!paid || intent.Progress.PaymentID != pay.ID)) || (intent.Progress.OrderID != "" && (!created || intent.Progress.OrderID != current.ID)) {
		return active(ErrIdempotencyConflict)
	}
	if reserved {
		intent.Progress.ReservationID = reservation.ID
	}
	if debited {
		intent.Progress.WalletDebitID = debit.ID
	}
	if paid {
		intent.Progress.PaymentID = pay.ID
	}
	if created {
		intent.Progress.OrderID = current.ID
	}
	if err = store.savePlaceProgress(ctx, *intent); err != nil {
		return active(err)
	}
	// Lookup, never initialize, after expiry. If a previous debit/reserve ACK was
	// lost, the same command lookup above recovers and compensates that record.
	if !paid && (!service.clock().UTC().Before(intent.Quote.ExpiresAt) || reserved && reservation.State == inventory.StateReleased || cashFound && (cashReservation.State == "RELEASED" || cashReservation.RefundedMinor > 0)) {
		if err = service.cancelUnchargedPlace(ctx, *intent, reservation, reserved, debit, debited); err != nil {
			return active(err)
		}
		return PlaceResult{}, "CANCELLED", ErrPlacementCancelled
	}
	if !reserved {
		if paid || created {
			return active(payment.ErrReconciliation)
		}
		if err = ctx.Err(); err != nil {
			return active(err)
		}
		reservation, _, err = service.reserveQCommerce(intent.Scope, placeStep(*intent, "stock"), intent.Reference, intent.Quote, intent.ReservationExpiresAt)
		if err != nil {
			return active(err)
		}
		reserved = true
		intent.Progress.ReservationID = reservation.ID
		if err = store.savePlaceProgress(ctx, *intent); err != nil {
			return active(err)
		}
	}
	if !paid && !debited && intent.Quote.WalletPointsRedeemed > 0 {
		if !service.clock().UTC().Before(intent.Quote.ExpiresAt) {
			if err = service.cancelUnchargedPlace(ctx, *intent, reservation, true, debit, false); err != nil {
				return active(err)
			}
			return PlaceResult{}, "CANCELLED", ErrPlacementCancelled
		}
		if err = ctx.Err(); err != nil {
			return active(err)
		}
		debit, _, err = service.redeemPlacePoints(ctx, *intent)
		if err != nil {
			return active(err)
		}
		debited = true
		intent.Progress.WalletDebitID = debit.ID
		if err = store.savePlaceProgress(ctx, *intent); err != nil {
			return active(err)
		}
	}
	if !paid && quoteCash(intent.Quote) > 0 && cashDebit == nil {
		if !service.clock().UTC().Before(intent.Quote.ExpiresAt) {
			if err = service.cancelUnchargedPlace(ctx, *intent, reservation, reserved, debit, debited); err != nil {
				return active(err)
			}
			return PlaceResult{}, "CANCELLED", ErrPlacementCancelled
		}
		if !cashFound {
			cashReservation, _, err = service.reservePlaceCash(ctx, *intent)
			if err != nil {
				return active(err)
			}
			cashFound = true
			intent.Progress.CashReservationID = cashReservation.ID
			if err = store.savePlaceProgress(ctx, *intent); err != nil {
				return active(err)
			}
		}
		cashEntry, _, err := service.commitPlaceCash(ctx, *intent, cashReservation.ID)
		if err != nil {
			return active(err)
		}
		cashDebit = &cashEntry
		intent.Progress.CashDebitID = cashEntry.ID
		if err = store.savePlaceProgress(ctx, *intent); err != nil {
			return active(err)
		}
	}
	if paid && intent.Quote.WalletPointsRedeemed > 0 && !debited {
		return active(payment.ErrReconciliation)
	}
	if !paid {
		payer := payment.Payer{}
		if service.deps.Payers != nil {
			payer, err = service.deps.Payers.ResolvePayer(ctx, intent.Scope)
			if err != nil {
				return active(err)
			}
		} else if payment.Method(intent.Method) == payment.MethodPaystack {
			return active(ErrPaymentMethod)
		}
		if !service.clock().UTC().Before(intent.Quote.ExpiresAt) {
			if err = service.cancelUnchargedPlace(ctx, *intent, reservation, true, debit, debited); err != nil {
				return active(err)
			}
			return PlaceResult{}, "CANCELLED", ErrPlacementCancelled
		}
		if err = ctx.Err(); err != nil {
			return active(err)
		}
		paymentCtx, paymentCancel := context.WithTimeout(ctx, intent.Quote.ExpiresAt.Sub(service.clock().UTC()))
		pay, _, err = payment.CreateHostedBefore(paymentCtx, service.deps.Payment, payScope, placeStep(*intent, "payment"), intent.Reference, payment.Method(intent.Method), payment.Money{AmountMinor: intent.Quote.Total.AmountMinor, Currency: intent.Quote.Total.Currency}, payer, intent.Quote.ExpiresAt)
		paymentCancel()
		if err != nil {
			return active(err)
		}
		paid = true
		intent.Progress.PaymentID = pay.ID
		if err = store.savePlaceProgress(ctx, *intent); err != nil {
			return active(err)
		}
	}
	if !created {
		if err = ctx.Err(); err != nil {
			return active(err)
		}
		snapshot := service.orderSnapshot(intent.Quote, reservation.ID, pay, intent.Policy)
		if snapshot.CashTender != nil {
			if cashDebit == nil {
				return active(payment.ErrReconciliation)
			}
			snapshot.CashTender.DebitID = cashDebit.ID
		}
		current, _, err = orders.CreatePending(orderScope(intent.Scope), placeStep(*intent, "order"), snapshot)
		if err != nil {
			return active(err)
		}
		intent.Progress.OrderID = current.ID
		if err = store.savePlaceProgress(ctx, *intent); err != nil {
			return active(err)
		}
	}
	p := process{scope: intent.Scope, reservationID: reservation.ID, orderID: current.ID, walletDebitID: intent.Progress.WalletDebitID}
	if err = store.linkPlaceProcess(ctx, *intent, p); err != nil {
		return active(err)
	}
	// Uncaptured sessions whose quote ended are cancelled before the stock hold
	// is reused. Captured money can still fulfill an existing valid hold.
	if current.Status == order.StatusPendingPayment && !placeCaptured(pay) && !service.clock().UTC().Before(intent.Quote.ExpiresAt) && reservation.State == inventory.StateReserved {
		reservation, err = service.deps.Inventory.Release(stockScope, reservation.ID)
		if err != nil {
			return active(err)
		}
	}
	if handled, settled, restoreErr := service.restoreExpiredCheckout(ctx, p, current, pay); restoreErr != nil {
		return active(restoreErr)
	} else if handled {
		if settled {
			return PlaceResult{}, "CANCELLED", ErrPlacementCancelled
		}
		return active(payment.ErrReconciliation)
	}
	if current.Status == order.StatusPendingPayment && (placeCaptured(pay) || pay.Method == payment.MethodCOD) {
		if err = service.verifyCashPurchase(ctx, intent.Scope, current); err != nil {
			return active(err)
		}
		if err = ctx.Err(); err != nil {
			return active(err)
		}
		reservation, err = service.deps.Inventory.Commit(stockScope, reservation.ID)
		if err != nil {
			return active(err)
		}
		current, _, err = service.deps.Orders.Transition(orderScope(intent.Scope), placeStep(*intent, "publish"), current.ID, current.Revision, order.StatusPlaced, "PLATFORM", "Authorized checkout stock committed")
		if err != nil {
			return active(err)
		}
	}
	var walletDebit *wallet.LedgerEntry
	if debited {
		walletDebit = &debit
	}
	result := PlaceResult{Quote: intent.Quote, Reservation: reservation, Payment: pay, Order: current, WalletDebit: walletDebit, CashWalletDebit: cashDebit}
	result, _, err = service.store.SavePlace(intent.Scope, intent.Key, intent.Fingerprint, result, p)
	if err != nil {
		return active(err)
	}
	service.drainOrderNotifications(ctx)
	return result, "COMPLETED", nil
}
func placeCaptured(value payment.Payment) bool {
	return value.Status == payment.StatusCaptured || value.Status == payment.StatusReconciled
}
func (service *Service) cancelUnchargedPlace(ctx context.Context, intent placeIntent, reservation inventory.Reservation, reserved bool, debit wallet.LedgerEntry, debited bool) error {
	if reserved && reservation.State == inventory.StateCommitted {
		return payment.ErrReconciliation
	}
	if err := service.compensateUnpublishedCash(ctx, intent); err != nil {
		return err
	}
	if debited {
		_, _, err := service.deps.Wallet.ReverseDebit(wallet.Scope{TenantID: intent.Scope.TenantID, Country: intent.Scope.Country, CustomerID: intent.Scope.CustomerID}, placeStep(intent, "wallet-reverse"), debit.ID, intent.Reference)
		if err != nil && !errors.Is(err, wallet.ErrAlreadyReversed) {
			return err
		}
	}
	if reserved && reservation.State == inventory.StateReserved {
		_, err := service.deps.Inventory.Release(inventory.Scope{TenantID: intent.Scope.TenantID, Country: intent.Scope.Country}, reservation.ID)
		return err
	}
	return nil
}
func samePlaceStockLines(left, right []inventory.Line) bool {
	if len(left) != len(right) {
		return false
	}
	values := make(map[string]int, len(left))
	for _, line := range left {
		values[line.VariantID] += line.Quantity
	}
	for _, line := range right {
		values[line.VariantID] -= line.Quantity
	}
	for _, remaining := range values {
		if remaining != 0 {
			return false
		}
	}
	return true
}
