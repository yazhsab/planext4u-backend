package purchasetender

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/payment"
)

// Quote contains only customer-visible money. Commercial policy, participant
// evidence and private vendor geography stay within the authorization boundary.
type Quote struct {
	Fingerprint       string         `json:"fingerprint"`
	SourceRevision    int64          `json:"source_revision"`
	Gross             payment.Money  `json:"gross"`
	WalletPoints      int64          `json:"wallet_points"`
	WalletApplied     payment.Money  `json:"wallet_applied"`
	CashWalletApplied payment.Money  `json:"cash_wallet_applied"`
	ExternalDue       payment.Money  `json:"external_due"`
	PaymentMethod     payment.Method `json:"payment_method"`
	ExpiresAt         time.Time      `json:"expires_at"`
}

type QuoteRequest struct {
	WalletPoints    int64 `json:"wallet_points"`
	CashWalletMinor int64 `json:"cash_wallet_minor"`
}

// Review binds an exact plan and owner-local authority. The source owner must
// recompute it in the original durable intent transaction before money moves.
func Review(plan Plan, revision int64, expiresAt time.Time, authority any) (Quote, error) {
	if plan.Validate() != nil || revision < 1 || expiresAt.IsZero() {
		return Quote{}, ErrInvalid
	}
	payload, err := json.Marshal(struct {
		Plan      Plan
		Revision  int64
		ExpiresAt time.Time
		Authority any
	}{plan, revision, expiresAt.UTC().Truncate(time.Microsecond), authority})
	if err != nil {
		return Quote{}, ErrInvalid
	}
	hash := sha256.Sum256(payload)
	return Quote{Fingerprint: hex.EncodeToString(hash[:]), SourceRevision: revision, Gross: plan.Gross, WalletPoints: plan.WalletPoints, WalletApplied: plan.WalletApplied, CashWalletApplied: plan.CashWalletApplied, ExternalDue: plan.ExternalDue, PaymentMethod: plan.PaymentMethod, ExpiresAt: expiresAt.UTC().Truncate(time.Microsecond)}, nil
}

// ExternalMethod selects a country-supported hosted method only after the
// reviewed rewards and cash have determined the exact external remainder.
func ExternalMethod(currency string, gross, points, pointValue, cash int64) payment.Method {
	if pointValue > 0 && points >= 0 && points <= gross/pointValue && cash >= 0 && cash == gross-points*pointValue {
		return payment.MethodWallet
	}
	if currency == "INR" {
		return payment.MethodRazorpay
	}
	if currency == "NGN" {
		return payment.MethodPaystack
	}
	return ""
}
