package bankverification

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
)

var (
	ErrForbidden   = errors.New("bank verification access is forbidden")
	ErrInvalid     = errors.New("bank verification request is invalid")
	ErrNotFound    = errors.New("bank verification was not found")
	ErrConflict    = errors.New("bank verification changed")
	ErrUnavailable = errors.New("bank verification provider is unavailable")
	ErrUnverified  = errors.New("bank account is not provider verified for this onboarding identity")
)

type Scope struct{ TenantID, Country, Subject, Role string }
type Account struct {
	Reference  string `json:"reference"`
	HolderName string `json:"holder_name"`
	Last4      string `json:"last4"`
	IFSC       string `json:"ifsc"`
}
type Session struct {
	ExpectedHolderName string    `json:"expected_holder_name"`
	ID                 string    `json:"id"`
	Status             string    `json:"status"`
	ContinueURL        string    `json:"continue_url,omitempty"`
	ExpiresAt          time.Time `json:"expires_at"`
	Account            *Account  `json:"account,omitempty"`
}
type Record struct {
	Scope                                           Scope
	ID, Reference, ExpectedName, ProviderID, Status string
	DestinationReference                            string
	ExpiresAt, UpdatedAt                            time.Time
	Revision                                        int64
	vendorReplacementEvidence                       *Account
}
type Result struct {
	ProviderID           string    `json:"id"`
	ClientReference      string    `json:"client_reference"`
	Status               string    `json:"status"`
	ContinueURL          string    `json:"continue_url,omitempty"`
	ExpiresAt            time.Time `json:"expires_at"`
	HolderName           string    `json:"holder_name,omitempty"`
	Last4                string    `json:"last4,omitempty"`
	IFSC                 string    `json:"ifsc,omitempty"`
	NameMatched          bool      `json:"name_matched"`
	DestinationReference string    `json:"destination_reference,omitempty"`
}
type Provider interface {
	Start(context.Context, string, string, string, string) (Result, error)
	Status(context.Context, string) (Result, error)
}
type Repository interface {
	Create(context.Context, Record) error
	Get(context.Context, Scope, string) (Record, error)
	Current(context.Context, Scope) (Record, error)
	ByReference(context.Context, Scope, string) (Record, error)
	Save(context.Context, Record, int64) error
	Ready(context.Context) error
}
type Authority interface {
	Resolve(context.Context, Scope, string, string) (Account, error)
}

// FranchiseEligibility is independent of the account's ordinary application
// role: only a currently licensed holder may open a franchise payout destination.
type FranchiseEligibility interface {
	EligibleFranchiseHolder(context.Context, Scope) (bool, error)
}

func NormalizeName(value string) string {
	return strings.Join(strings.FieldsFunc(strings.ToUpper(value), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ")
}
func Resolve(ctx context.Context, authority Authority, scope Scope, reference, name string) (Account, error) {
	if authority == nil {
		return Account{}, ErrUnavailable
	}
	return authority.Resolve(ctx, scope, reference, name)
}
