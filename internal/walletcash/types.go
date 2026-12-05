// Package walletcash owns spendable monetary liabilities separately from points.
package walletcash

import (
	"context"
	"errors"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/payment"
)

var (
	ErrInvalid            = errors.New("invalid monetary wallet request")
	ErrNotFound           = errors.New("monetary wallet record not found")
	ErrConflict           = errors.New("monetary wallet command changed")
	ErrInsufficient       = errors.New("insufficient available monetary wallet funds")
	ErrPending            = errors.New("monetary wallet recovery pending")
	ErrReview             = errors.New("monetary wallet funding requires review")
	ErrExpired            = errors.New("monetary purchase authorization expired")
	ErrConsentUnavailable = errors.New("monetary purchase consent authority is unavailable")
)

type Scope struct{ TenantID, Country, CustomerID string }
type Source struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}
type Entry struct {
	ID                string    `json:"id"`
	Type              string    `json:"type"`
	DeltaMinor        int64     `json:"delta_minor"`
	BalanceAfterMinor int64     `json:"balance_after_minor"`
	Currency          string    `json:"currency"`
	Source            Source    `json:"source"`
	TopupID           string    `json:"topup_id,omitempty"`
	ReservationID     string    `json:"reservation_id,omitempty"`
	DebitEntryID      string    `json:"debit_entry_id,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
}
type Account struct {
	Currency               string  `json:"currency"`
	BalanceMinor           int64   `json:"balance_minor"`
	ReservedMinor          int64   `json:"reserved_minor"`
	FundingHoldMinor       int64   `json:"funding_hold_minor"`
	AvailableMinor         int64   `json:"available_minor"`
	DebtMinor              int64   `json:"debt_minor"`
	Revision               int64   `json:"revision"`
	RequiresReconciliation bool    `json:"requires_reconciliation"`
	Entries                []Entry `json:"entries"`
}
type Reservation struct {
	AuthorizedUntil *time.Time    `json:"authorized_until,omitempty"`
	RefundedMinor   int64         `json:"refunded_minor,omitempty"`
	ID              string        `json:"id"`
	Source          Source        `json:"source"`
	Amount          payment.Money `json:"amount"`
	State           string        `json:"state"`
}
type TopupRequest struct {
	AmountMinor   int64          `json:"amount_minor"`
	Currency      string         `json:"currency"`
	PaymentMethod payment.Method `json:"payment_method"`
}
type Topup struct {
	ID            string           `json:"id"`
	Amount        payment.Money    `json:"amount"`
	State         string           `json:"state"`
	CreditedMinor int64            `json:"credited_minor"`
	RefundedMinor int64            `json:"refunded_minor"`
	ExpiresAt     time.Time        `json:"expires_at"`
	Payment       *payment.Payment `json:"payment,omitempty"`
	CreatedAt     time.Time        `json:"created_at"`
}
type PaymentService interface {
	CreateWithPayerBefore(context.Context, payment.Scope, string, string, payment.Method, payment.Money, payment.Payer, time.Time) (payment.Payment, bool, error)
	CreateWithPayer(context.Context, payment.Scope, string, string, payment.Method, payment.Money, payment.Payer) (payment.Payment, bool, error)
	FindPaymentByCommand(context.Context, payment.Scope, string) (payment.Payment, bool, error)
	Get(payment.Scope, string) (payment.Payment, error)
	RequestRefundOnce(context.Context, payment.Scope, string, payment.Money, string) (payment.Payment, error)
}
