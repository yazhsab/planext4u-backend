package bookingbalance

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

type monetaryWallet = purchasetender.MonetaryWallet

type bookingDepositQuery interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// SetMonetaryWallet supplies independent original debit and current funding
// authority. A reduced provider payment never establishes the full deposit.
func (s *Service) SetMonetaryWallet(cash purchasetender.MonetaryWallet) { s.cash = cash }

func (s *Service) verifyReviewedDeposit(ctx context.Context, query bookingDepositQuery, f bookingFact, p payment.Payment) (bool, error) {
	var raw, progress []byte
	err := query.QueryRow(ctx, `SELECT authorized_terms,progress FROM booking.creation_intents WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND state='COMPLETED'`, f.ID, f.Scope.TenantID, f.Scope.Country, f.Scope.CustomerID).Scan(&raw, &progress)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil {
		return false, ErrIncomplete
	}
	if _, exists := envelope["Tender"]; !exists {
		return false, nil
	}
	var original struct {
		ID        string
		Scope     Scope
		Amount    payment.Money
		ExpiresAt time.Time
		Policy    struct{ WalletPointValueMinor int64 }
		Tender    *purchasetender.Plan
		Request   struct {
			WalletPoints    int64          `json:"wallet_points"`
			CashWalletMinor int64          `json:"cash_wallet_minor"`
			PaymentMethod   payment.Method `json:"payment_method"`
		}
	}
	var effects struct {
		PaymentID, WalletDebitID string
		Cash                     purchasetender.CashProgress
	}
	if json.Unmarshal(raw, &original) != nil || json.Unmarshal(progress, &effects) != nil || original.Tender == nil {
		return true, ErrIncomplete
	}
	plan := original.Tender
	if plan.Validate() != nil || original.ID != f.ID || original.Scope != f.Scope || original.Amount != (payment.Money{AmountMinor: f.Advance, Currency: f.Currency}) || plan.Gross != original.Amount || original.Policy.WalletPointValueMinor != plan.PointValueMinor || original.ExpiresAt.IsZero() || effects.PaymentID != f.PaymentID || original.Request.PaymentMethod != plan.PaymentMethod || original.Request.WalletPoints != plan.WalletPoints || original.Request.CashWalletMinor != plan.CashWalletApplied.AmountMinor {
		return true, ErrIncomplete
	}
	if p.ID != f.PaymentID || p.OrderReference != f.ID || p.Method != f.Method || p.Method != plan.PaymentMethod || p.Amount != plan.ExternalDue || !captured(p.Status) || (p.RefundAmount != nil && p.RefundAmount.AmountMinor != 0) {
		return true, ErrIncomplete
	}
	var valid bool
	if err := query.QueryRow(ctx, `SELECT COALESCE(has_tender AND valid,false) FROM booking.reviewed_purchase_terms WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, f.ID, f.Scope.TenantID, f.Scope.Country, f.Scope.CustomerID).Scan(&valid); err != nil {
		return true, err
	}
	if !valid {
		return true, ErrIncomplete
	}
	if plan.WalletPoints > 0 {
		if !validID(effects.WalletDebitID) {
			return true, ErrIncomplete
		}
		if err := query.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet.franchise_debit_receipts w JOIN booking.bookings b ON b.wallet_debit_entry_id=w.id
 WHERE b.id=$1 AND b.tenant_id=$2 AND b.country=$3 AND b.customer_identity_id=$4 AND w.id=$5 AND w.tenant_id=$2 AND w.country=$3 AND w.customer_identity_id=$4 AND w.source_reference=$1::text AND w.points=$6 AND w.unreversed)`, f.ID, f.Scope.TenantID, f.Scope.Country, f.Scope.CustomerID, effects.WalletDebitID, plan.WalletPoints).Scan(&valid); err != nil {
			return true, err
		}
		if !valid {
			return true, ErrIncomplete
		}
	} else if effects.WalletDebitID != "" {
		return true, ErrIncomplete
	}
	if plan.CashWalletApplied.AmountMinor > 0 {
		purchase := purchasetender.CashPurchase{Scope: walletcash.Scope{TenantID: f.Scope.TenantID, Country: f.Scope.Country, CustomerID: f.Scope.CustomerID}, Source: walletcash.Source{Kind: "BOOKING", ID: f.ID}, Amount: plan.CashWalletApplied, ExpiresAt: original.ExpiresAt, Key: "booking-create-" + f.ID + "-cash"}
		if err := purchase.VerifyCommitted(ctx, s.cash, effects.Cash, true); err != nil {
			return true, errors.Join(ErrIncomplete, err)
		}
	} else if effects.Cash.DebitID != "" || effects.Cash.ReservationID != "" {
		return true, ErrIncomplete
	}
	return true, nil
}
