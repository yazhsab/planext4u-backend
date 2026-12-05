package booking

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type bookingPaymentLookup interface {
	FindPaymentByCommand(context.Context, payment.Scope, string) (payment.Payment, bool, error)
}
type bookingDebitLookup interface {
	FindDebitByCommand(context.Context, wallet.Scope, string) (wallet.LedgerEntry, bool, error)
}

func createEffectKey(value createIntent, kind string) string {
	return "booking-create-" + value.ID + "-" + kind
}

func bookingWalletPoints(amount, denom int64) (int64, error) {
	if amount <= 0 || denom <= 0 {
		return 0, ErrPolicyDenied
	}
	points := amount / denom
	if amount%denom != 0 {
		if points == math.MaxInt64 {
			return 0, ErrPolicyDenied
		}
		points++
	}
	return points, nil
}

func (service *PostgresService) createDurably(ctx context.Context, scope Scope, key string, request CreateBookingRequest) (Booking, bool, error) {
	if ctx == nil || !postgresBookingScope(scope) || !validIdempotencyKey(key) || !postgresUUID(request.HoldID) || !validBookingMethod(request.PaymentMethod) {
		return Booking{}, false, ErrInvalidRequest
	}
	if !postgresUUID(request.AddressID) {
		return Booking{}, false, ErrAddressRequired
	}
	ctx, cancel := context.WithTimeout(ctx, bookingOperationTimeout)
	defer cancel()
	value, legacy, replay, err := service.authorizeCreate(ctx, scope, key, request)
	if err != nil {
		return Booking{}, false, err
	}
	if legacy != nil {
		return *legacy, true, nil
	}
	if value.State != "ACTIVE" {
		result, err := service.loadBooking(ctx, service.pool, value.ID, false)
		if value.State == "CANCELLED" && errors.Is(err, pgx.ErrNoRows) {
			return Booking{}, replay, ErrHoldExpired
		}
		return result, true, err
	}
	claimed, found, err := service.claimCreateIntent(ctx, value.ID)
	if err != nil {
		return Booking{}, replay, err
	}
	if !found {
		return Booking{}, replay, ErrCreationPending
	}
	result, terminal, err := service.executeCreateIntent(ctx, &claimed)
	if !terminal {
		if releaseErr := service.releaseCreateIntent(ctx, claimed); releaseErr != nil {
			return Booking{}, replay, ErrCreationPending
		}
	}
	if err != nil && !terminal {
		err = errors.Join(ErrCreationPending, err)
	}
	return result, replay, err
}

// RecoverCreateIntents resumes frozen authorizations after any process crash.
// The intent and consumed hold precede all independent financial effects.
func (service *PostgresService) RecoverCreateIntents(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	count := 0
	var failure error
	for range limit {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		value, found, err := service.claimCreateIntent(ctx, "")
		if err != nil {
			return count, err
		}
		if !found {
			break
		}
		attempt, cancel := context.WithTimeout(ctx, bookingOperationTimeout)
		_, terminal, runErr := service.executeCreateIntent(attempt, &value)
		cancel()
		if !terminal {
			if err = service.releaseCreateIntent(ctx, value); err != nil {
				return count, err
			}
		}
		if terminal {
			count++
		}
		if runErr != nil && !errors.Is(runErr, ErrHoldExpired) {
			failure = ErrCreationPending
		}
	}
	return count, failure
}

func (service *PostgresService) executeCreateIntent(ctx context.Context, value *createIntent) (Booking, bool, error) {
	payScope := payment.Scope{TenantID: value.Scope.TenantID, Country: value.Scope.Country, CustomerID: value.Scope.CustomerID}
	walletScope := wallet.Scope{TenantID: value.Scope.TenantID, Country: value.Scope.Country, CustomerID: value.Scope.CustomerID}
	expected := bookingExternalAmount(*value)
	needsPoints := value.Request.PaymentMethod == payment.MethodWallet
	if value.Tender != nil {
		if value.Tender.Validate() != nil || value.Tender.Gross != (payment.Money{AmountMinor: value.Amount.AmountMinor, Currency: value.Amount.Currency}) || value.Tender.PaymentMethod != value.Request.PaymentMethod || value.Tender.WalletPoints != value.Request.WalletPoints {
			return Booking{}, false, payment.ErrReconciliation
		}
		needsPoints = value.Tender.WalletPoints > 0
	}
	lookup, ok := service.payments.(bookingPaymentLookup)
	if !ok {
		return Booking{}, false, payment.ErrProviderUnavailable
	}
	actual, hasPayment, err := lookup.FindPaymentByCommand(ctx, payScope, createEffectKey(*value, "payment"))
	if err != nil {
		return Booking{}, false, err
	}
	if hasPayment && (actual.ID == "" || actual.OrderReference != value.ID || actual.Method != value.Request.PaymentMethod || actual.Amount != expected) {
		return Booking{}, false, payment.ErrReconciliation
	}
	var debit *wallet.LedgerEntry
	if needsPoints {
		lookup, ok := service.wallet.(bookingDebitLookup)
		if !ok {
			return Booking{}, false, payment.ErrProviderUnavailable
		}
		entry, found, err := lookup.FindDebitByCommand(ctx, walletScope, createEffectKey(*value, "wallet"))
		if err != nil {
			return Booking{}, false, err
		}
		if found {
			debit = &entry
		}
	}
	if value.Progress.PaymentID != "" && (!hasPayment || value.Progress.PaymentID != actual.ID) || value.Progress.WalletDebitID != "" && (debit == nil || value.Progress.WalletDebitID != debit.ID) {
		return Booking{}, false, ErrIdempotencyConflict
	}
	if !hasPayment && !service.Now().Before(value.ExpiresAt) {
		if debit != nil {
			if err = service.reverseCreateDebit(ctx, *value, *debit); err != nil {
				return Booking{}, false, err
			}
		}
		if value.Tender != nil && value.Tender.CashWalletApplied.AmountMinor > 0 {
			if err = bookingCashPurchase(*value).Cancel(ctx, service.cash, value.Progress.Cash); err != nil {
				return Booking{}, false, err
			}
		}
		if err = service.finishUnpaidCreation(ctx, *value); err != nil {
			return Booking{}, false, err
		}
		return Booking{}, true, ErrHoldExpired
	}
	if needsPoints {
		points, err := bookingWalletPoints(value.Amount.AmountMinor, value.Policy.WalletPointValueMinor)
		if err != nil {
			return Booking{}, false, err
		}
		if value.Tender != nil {
			points = value.Tender.WalletPoints
		}
		if hasPayment && debit == nil {
			return Booking{}, false, payment.ErrReconciliation
		}
		if debit == nil {
			var entry wallet.LedgerEntry
			var err error
			if value.Tender != nil {
				authorized, ok := service.wallet.(interface {
					RedeemBefore(context.Context, wallet.Scope, string, string, int64, time.Time) (wallet.LedgerEntry, bool, error)
				})
				if !ok {
					return Booking{}, false, payment.ErrProviderUnavailable
				}
				entry, _, err = authorized.RedeemBefore(ctx, walletScope, createEffectKey(*value, "wallet"), value.ID, points, value.ExpiresAt)
			} else {
				entry, _, err = service.wallet.Redeem(walletScope, createEffectKey(*value, "wallet"), value.ID, points)
			}
			if err != nil {
				return Booking{}, false, err
			}
			debit = &entry
		}
		if debit.ID == "" || debit.Type != wallet.EntryDebit || debit.SourceReference != value.ID || debit.DeltaPoints != -points {
			return Booking{}, false, ErrIdempotencyConflict
		}
		value.Progress.WalletDebitID = debit.ID
		if err = service.saveCreateProgress(ctx, *value); err != nil {
			return Booking{}, false, err
		}
	}
	if value.Tender != nil && value.Tender.CashWalletApplied.AmountMinor > 0 {
		if hasPayment && value.Progress.Cash.DebitID == "" {
			return Booking{}, false, payment.ErrReconciliation
		}
		if hasPayment && (!service.Now().Before(value.ExpiresAt) || actual.Status == payment.StatusCancelled || actual.Status == payment.StatusFailedFinal || actual.Status == payment.StatusRefunded) {
			err = bookingCashPurchase(*value).VerifyCommitted(ctx, service.cash, value.Progress.Cash, false)
		} else {
			err = bookingCashPurchase(*value).Commit(ctx, service.cash, &value.Progress.Cash, func() error { return service.saveCreateProgress(ctx, *value) })
		}
		if err != nil {
			return Booking{}, false, err
		}
	}
	if !hasPayment && !service.Now().Before(value.ExpiresAt) {
		if debit != nil {
			if err = service.reverseCreateDebit(ctx, *value, *debit); err != nil {
				return Booking{}, false, err
			}
		}
		if value.Tender != nil && value.Tender.CashWalletApplied.AmountMinor > 0 {
			if err = bookingCashPurchase(*value).Cancel(ctx, service.cash, value.Progress.Cash); err != nil {
				return Booking{}, false, err
			}
		}
		if err = service.finishUnpaidCreation(ctx, *value); err != nil {
			return Booking{}, false, err
		}
		return Booking{}, true, ErrHoldExpired
	}
	if !hasPayment {
		actual, _, err = service.createBookingPaymentBefore(ctx, value.Scope, createEffectKey(*value, "payment"), value.ID, value.Request.PaymentMethod, expected, value.ExpiresAt)
		if err != nil {
			// A committed payment row may survive a lost HTTP acknowledgement.
			found, exists, lookupErr := lookup.FindPaymentByCommand(ctx, payScope, createEffectKey(*value, "payment"))
			if lookupErr != nil {
				return Booking{}, false, lookupErr
			}
			if !exists {
				return Booking{}, false, err
			}
			actual = found
		}
	}
	if actual.ID == "" || actual.OrderReference != value.ID || actual.Method != value.Request.PaymentMethod || actual.Amount != expected {
		return Booking{}, false, ErrIdempotencyConflict
	}
	value.Progress.PaymentID = actual.ID
	if err = service.saveCreateProgress(ctx, *value); err != nil {
		return Booking{}, false, err
	}
	result, needsCompensation, err := service.publishCreation(ctx, *value, actual, debit)
	if err != nil {
		return Booking{}, false, err
	}
	if !needsCompensation {
		return result, true, nil
	}
	if err = service.compensateBooking(ctx, &result, "Booking authorization expired or its reserved appointment is unavailable"); err != nil {
		return result, false, err
	}
	if err = service.finishCancelledCreation(ctx, *value, &result); err != nil {
		return result, false, err
	}
	return result, true, nil
}

func (service *PostgresService) reverseCreateDebit(ctx context.Context, value createIntent, debit wallet.LedgerEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	points, err := bookingWalletPoints(value.Amount.AmountMinor, value.Policy.WalletPointValueMinor)
	if err != nil {
		return err
	}
	if value.Tender != nil {
		points = value.Tender.WalletPoints
	}
	if debit.SourceReference != value.ID || debit.DeltaPoints != -points {
		return ErrIdempotencyConflict
	}
	_, _, err = service.wallet.ReverseDebit(wallet.Scope{TenantID: value.Scope.TenantID, Country: value.Scope.Country, CustomerID: value.Scope.CustomerID}, createEffectKey(value, "wallet-reverse"), debit.ID, value.ID)
	if errors.Is(err, wallet.ErrAlreadyReversed) {
		return nil
	}
	return err
}

func (service *PostgresService) finishUnpaidCreation(ctx context.Context, value createIntent) error {
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = service.finishCreationTx(ctx, tx, value, "CANCELLED"); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE booking.slot_holds SET status='RELEASED' WHERE id=$1 AND status='CONSUMED'`, value.Request.HoldID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (service *PostgresService) finishCreationTx(ctx context.Context, tx pgx.Tx, value createIntent, state string) error {
	r, err := tx.Exec(ctx, `UPDATE booking.creation_intents SET state=$1,next_attempt_at=NULL,lease_token=NULL,lease_until=NULL,updated_at=$2 WHERE id=$3 AND state='ACTIVE' AND lease_token=$4 AND lease_until>$2`, state, service.Now(), value.ID, value.Token)
	if err == nil && r.RowsAffected() != 1 {
		return ErrCreationPending
	}
	return err
}

func (service *PostgresService) publishCreation(ctx context.Context, intent createIntent, actual payment.Payment, debit *wallet.LedgerEntry) (Booking, bool, error) {
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Booking{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Lease ownership and source publication share one commit. A retry cannot
	// release capacity while a previous executor is publishing the source.
	var id string
	if err = tx.QueryRow(ctx, `SELECT id::text FROM booking.creation_intents WHERE id=$1 AND state='ACTIVE' AND lease_token=$2 AND lease_until>$3 FOR UPDATE`, intent.ID, intent.Token, service.Now()).Scan(&id); err != nil {
		return Booking{}, false, ErrCreationPending
	}
	existing, err := service.loadBooking(ctx, tx, intent.ID, true)
	if err == nil {
		if existing.scope != intent.Scope || existing.Payment.ID != actual.ID {
			return Booking{}, false, ErrIdempotencyConflict
		}
		if existing.Status == StatusCancelRequested {
			return existing, true, tx.Commit(ctx)
		}
		if err = service.finishCreationTx(ctx, tx, intent, "COMPLETED"); err != nil {
			return Booking{}, false, err
		}
		return existing, false, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Booking{}, false, err
	}
	now := service.Now()
	var active bool
	var starts, ends time.Time
	var provider string
	var capacity int
	err = tx.QueryRow(ctx, `SELECT o.active,s.starts_at,s.ends_at,s.provider_id::text,s.capacity FROM booking.slots s JOIN booking.offerings o ON o.id=s.offering_id WHERE s.id=$1 AND o.tenant_id=$2 AND o.country=$3 FOR UPDATE OF s`, intent.Slot.ID, intent.Scope.TenantID, intent.Scope.Country).Scan(&active, &starts, &ends, &provider, &capacity)
	if err != nil {
		return Booking{}, false, err
	}
	var reserved int
	err = tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM booking.slot_holds WHERE slot_id=$1 AND status='HELD' AND expires_at>$2)+(SELECT count(*) FROM booking.creation_intents WHERE slot_id=$1 AND state='ACTIVE' AND id<>$3 AND NOT EXISTS(SELECT 1 FROM booking.bookings b WHERE b.id=booking.creation_intents.id))+(SELECT count(*) FROM booking.bookings WHERE slot_id=$1 AND status NOT IN ('CANCELLED','DECLINED','DECLINE_REQUESTED','CANCEL_REQUESTED'))`, intent.Slot.ID, now, intent.ID).Scan(&reserved)
	if err != nil {
		return Booking{}, false, err
	}
	unavailable := intent.Progress.CancellationRequired || !active || !starts.Equal(intent.Slot.StartsAt) || !ends.Equal(intent.Slot.EndsAt) || provider != intent.Offering.ProviderID || !starts.After(now) || reserved >= capacity
	status := StatusPendingPayment
	if paymentCaptured(actual.Status) {
		status = StatusRequested
	}
	if unavailable || paymentCaptured(actual.Status) && actual.UpdatedAt.After(intent.ExpiresAt) || !paymentCaptured(actual.Status) && !now.Before(intent.ExpiresAt) || actual.Status == payment.StatusCancelled || actual.Status == payment.StatusFailedFinal {
		status = StatusCancelRequested
	}
	result := Booking{ID: intent.ID, Revision: 1, Status: status, Offering: intent.Offering, Slot: intent.Slot, Price: intent.Offering.Price, AmountDue: intent.Amount, Payment: actual, ServiceAddress: cloneServiceAddress(&intent.Address), FreeReschedulesLeft: intent.Policy.MaximumFreeReschedules, CreatedAt: intent.CreatedAt, UpdatedAt: now, scope: intent.Scope, walletDebit: debit, paymentExpiresAt: intent.ExpiresAt, Timeline: []TimelineEvent{{Status: status, Actor: "SYSTEM", CreatedAt: now}}}
	if err = applyBookingTender(&result, intent); err != nil {
		return Booking{}, false, err
	}
	if result.tender != nil && status != StatusCancelRequested {
		if err = service.verifyBookingTender(ctx, tx, result); err != nil {
			return Booking{}, false, err
		}
	}
	result.AllowedActions = customerActions(result)
	if err = insertBooking(ctx, tx, result); err != nil {
		return Booking{}, false, err
	}
	if err = insertTimeline(ctx, tx, result.ID, result.Timeline); err != nil {
		return Booking{}, false, err
	}
	if status != StatusCancelRequested {
		if err = service.finishCreationTx(ctx, tx, intent, "COMPLETED"); err != nil {
			return Booking{}, false, err
		}
	}
	if err = storeBookingReplay(ctx, tx, intent.Scope.TenantID, intent.Scope.Country, intent.Scope.CustomerID, "create:"+intent.Key, createFingerprint(intent.Request), result, now); err != nil {
		return Booking{}, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Booking{}, false, mapBookingCommit(err)
	}
	return result, status == StatusCancelRequested, nil
}

func (service *PostgresService) finishCancelledCreation(ctx context.Context, intent createIntent, value *Booking) error {
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := service.loadBooking(ctx, tx, intent.ID, true)
	if err != nil {
		return err
	}
	if current.scope != intent.Scope || current.Status != StatusCancelRequested || current.Payment.ID != value.Payment.ID {
		return ErrIdempotencyConflict
	}
	current.Payment = value.Payment
	service.transition(&current, StatusCancelled, "SYSTEM", "Creation compensation intent recorded")
	if err = service.updateBooking(ctx, tx, current); err != nil {
		return err
	}
	if err = insertTimeline(ctx, tx, current.ID, current.Timeline[len(current.Timeline)-1:]); err != nil {
		return err
	}
	if err = service.finishCreationTx(ctx, tx, intent, "CANCELLED"); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE booking.slot_holds SET status='RELEASED' WHERE id=$1 AND status='CONSUMED'`, intent.Request.HoldID); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return mapBookingCommit(err)
	}
	*value = current
	return nil
}
