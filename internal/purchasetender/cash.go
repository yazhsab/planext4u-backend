package purchasetender

import (
	"context"
	"fmt"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

// MonetaryWallet supplies independently recoverable facts, never a caller's
// success flag. Deadline-aware methods are mandatory for new authorizations.
type MonetaryWallet interface {
	PurchaseAuthorizationReady(context.Context) error
	Account(context.Context, walletcash.Scope) (walletcash.Account, error)
	LookupPurchase(context.Context, walletcash.Scope, walletcash.Source) (walletcash.Reservation, *walletcash.Entry, bool, error)
	ReserveBefore(context.Context, walletcash.Scope, string, walletcash.Source, payment.Money, time.Time) (walletcash.Reservation, bool, error)
	CommitBefore(context.Context, walletcash.Scope, string, string, time.Time) (walletcash.Entry, bool, error)
	Release(context.Context, walletcash.Scope, string, string) (walletcash.Reservation, bool, error)
	Refund(context.Context, walletcash.Scope, string, string, walletcash.Source, payment.Money) (walletcash.Entry, bool, error)
}

type CashProgress struct {
	ReservationID string `json:"reservation_id,omitempty"`
	DebitID       string `json:"debit_id,omitempty"`
}

// CashPurchase binds every read, retry and compensation to the purchased source.
type CashPurchase struct {
	Scope     walletcash.Scope
	Source    walletcash.Source
	Amount    payment.Money
	ExpiresAt time.Time
	Key       string
}

func (p CashPurchase) inspect(ctx context.Context, w MonetaryWallet, progress CashProgress) (walletcash.Reservation, *walletcash.Entry, bool, error) {
	if w == nil || p.Amount.AmountMinor <= 0 || p.ExpiresAt.IsZero() || p.Key == "" {
		return walletcash.Reservation{}, nil, false, ErrInvalid
	}
	r, d, found, err := w.LookupPurchase(ctx, p.Scope, p.Source)
	if err != nil {
		return r, d, found, err
	}
	if !found {
		if progress.ReservationID != "" || progress.DebitID != "" {
			return r, d, found, payment.ErrReconciliation
		}
		return r, d, false, nil
	}
	deadline := p.ExpiresAt.UTC().Truncate(time.Microsecond)
	if r.ID == "" || r.Source != p.Source || r.Amount != p.Amount || r.AuthorizedUntil == nil || !r.AuthorizedUntil.Equal(deadline) || (progress.ReservationID != "" && progress.ReservationID != r.ID) || r.RefundedMinor < 0 || r.RefundedMinor > p.Amount.AmountMinor {
		return r, d, found, payment.ErrReconciliation
	}
	if r.State == "COMMITTED" {
		if d == nil || d.ID == "" || d.Type != "DEBIT" || d.Source != p.Source || d.ReservationID != r.ID || d.Currency != p.Amount.Currency || d.DeltaMinor != -p.Amount.AmountMinor || (progress.DebitID != "" && progress.DebitID != d.ID) {
			return r, d, found, payment.ErrReconciliation
		}
	} else if d != nil || progress.DebitID != "" || (r.State != "RESERVED" && r.State != "RELEASED") {
		return r, d, found, payment.ErrReconciliation
	}
	return r, d, true, nil
}

// Commit persists progress after each recovered effect. A lost acknowledgement
// is reconciled by source identity before any write is repeated.
func (p CashPurchase) Commit(ctx context.Context, w MonetaryWallet, progress *CashProgress, save func() error) error {
	if progress == nil || save == nil {
		return ErrInvalid
	}
	r, d, found, err := p.inspect(ctx, w, *progress)
	if err != nil {
		return err
	}
	if found && (r.State == "RELEASED" || r.RefundedMinor != 0) {
		return payment.ErrReconciliation
	}
	if !found {
		if _, _, err = w.ReserveBefore(ctx, p.Scope, p.Key+"-reserve", p.Source, p.Amount, p.ExpiresAt); err != nil {
			return err
		}
		r, d, found, err = p.inspect(ctx, w, *progress)
		if err != nil {
			return err
		}
		if !found {
			return payment.ErrReconciliation
		}
	}
	progress.ReservationID = r.ID
	if d != nil {
		progress.DebitID = d.ID
	}
	if err = save(); err != nil {
		return err
	}
	if d == nil {
		if _, _, err = w.CommitBefore(ctx, p.Scope, p.Key+"-commit", r.ID, p.ExpiresAt); err != nil {
			return err
		}
		r, d, found, err = p.inspect(ctx, w, *progress)
		if err != nil {
			return err
		}
		if !found || d == nil || r.RefundedMinor != 0 {
			return payment.ErrReconciliation
		}
		progress.DebitID = d.ID
		if err = save(); err != nil {
			return err
		}
	}
	return p.VerifyCommitted(ctx, w, *progress, true)
}

// VerifyCommitted can validate an existing debit without demanding healthy
// live funding when the source is already being cancelled. A funding reversal
// must prevent new fulfillment, but must not obstruct returning its own debit.
func (p CashPurchase) VerifyCommitted(ctx context.Context, w MonetaryWallet, progress CashProgress, requireFunding bool) error {
	r, d, found, err := p.inspect(ctx, w, progress)
	if err != nil {
		return err
	}
	if !found || d == nil || r.State != "COMMITTED" || r.RefundedMinor != 0 {
		return payment.ErrReconciliation
	}
	if !requireFunding {
		return nil
	}
	a, err := w.Account(ctx, p.Scope)
	if err != nil {
		return err
	}
	if a.Currency != p.Amount.Currency || a.RequiresReconciliation || a.DebtMinor != 0 || a.FundingHoldMinor != 0 {
		return walletcash.ErrReview
	}
	return nil
}

// Cancel is called only after the owning source has durably decided not to
// fulfill. It returns exactly the unreturned original debit, including after a
// partial return or lost refund acknowledgement; expiry alone is not authority.
func (p CashPurchase) Cancel(ctx context.Context, w MonetaryWallet, progress CashProgress) error {
	r, d, found, err := p.inspect(ctx, w, progress)
	if err != nil || !found {
		return err
	}
	if r.State == "RELEASED" || r.RefundedMinor == p.Amount.AmountMinor {
		return nil
	}
	if d == nil {
		_, _, err = w.Release(ctx, p.Scope, p.Key+"-release", r.ID)
		return err
	}
	remaining := p.Amount.AmountMinor - r.RefundedMinor
	// The cumulative boundary forms the key. If another acknowledged partial
	// return was made, its new remainder receives a distinct immutable command.
	key := fmt.Sprintf("%s-refund-%d", p.Key, r.RefundedMinor)
	_, _, err = w.Refund(ctx, p.Scope, key, d.ID, p.Source, payment.Money{AmountMinor: remaining, Currency: p.Amount.Currency})
	return err
}
