// Package bookingbalance owns explicitly authorized service-booking remainders.
package bookingbalance

import (
	"context"
	"errors"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/payment"
)

var (
	ErrInvalid    = errors.New("invalid booking balance request")
	ErrNotFound   = errors.New("booking balance not found")
	ErrConflict   = errors.New("booking balance changed")
	ErrIncomplete = errors.New("original booking payment requires review")
	ErrPending    = errors.New("booking balance recovery pending")
)

type Scope struct{ TenantID, Country, CustomerID string }
type Request struct {
	ExpectedRevision int64          `json:"expected_revision"`
	PaymentMethod    payment.Method `json:"payment_method"`
}
type View struct {
	BookingID       string           `json:"booking_id"`
	BookingRevision int64            `json:"booking_revision"`
	Price           payment.Money    `json:"price"`
	Advance         payment.Money    `json:"advance"`
	Balance         payment.Money    `json:"balance"`
	State           string           `json:"state"`
	IntentID        string           `json:"intent_id,omitempty"`
	ExpiresAt       *time.Time       `json:"expires_at,omitempty"`
	Payment         *payment.Payment `json:"payment,omitempty"`
	AllowedMethods  []payment.Method `json:"allowed_methods"`
}
type PaymentService interface {
	CreateWithPayerBefore(context.Context, payment.Scope, string, string, payment.Method, payment.Money, payment.Payer, time.Time) (payment.Payment, bool, error)
	CreateWithPayer(context.Context, payment.Scope, string, string, payment.Method, payment.Money, payment.Payer) (payment.Payment, bool, error)
	Get(payment.Scope, string) (payment.Payment, error)
	FindPaymentByCommand(context.Context, payment.Scope, string) (payment.Payment, bool, error)
	CancelUncaptured(payment.Scope, string) (payment.Payment, error)
	RequestRefundOnce(context.Context, payment.Scope, string, payment.Money, string) (payment.Payment, error)
}

type bookingFact struct {
	ID                  string
	Scope               Scope
	Revision            int64
	Status              string
	Price, Advance      int64
	Currency, PaymentID string
	Method              payment.Method
}
type intent struct {
	ID, Key, Fingerprint string
	Fact                 bookingFact
	Method               payment.Method
	State, PaymentID     string
	ExpiresAt            time.Time
}
