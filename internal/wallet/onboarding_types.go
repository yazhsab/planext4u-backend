package wallet

import (
	"context"
	"github.com/jackc/pgx/v5"
	"time"
)

// OnboardingGrant is returned only by the server-side authority callback. No
// public wallet request can supply its amounts, peer identity or device key.
type OnboardingGrant struct {
	CompletionID                                                 string
	Scope                                                        Scope
	EventKind                                                    string
	PolicyID, PolicyFingerprint                                  string
	OccurredAt                                                   time.Time
	WelcomePoints, ReferralSenderPoints, ReferralRecipientPoints int64
	WelcomeExpiresAt, ReferralExpiresAt                          time.Time
	WelcomeDeviceAccountLimit                                    int64
	PrivateDeviceHash                                            string
	Referrer                                                     *Scope
	ReferrerPrivateDeviceHash                                    string
	RequireDistinctReferralDevice                                bool
}
type OnboardingAuthority func(context.Context, pgx.Tx, string) (OnboardingGrant, error)
type RegistrationReferralGuard func(context.Context, pgx.Tx, Scope, string) error

type OnboardingCredit struct {
	Kind               string      `json:"kind"`
	Scope              Scope       `json:"scope"`
	CommandKey         string      `json:"command_key"`
	SourceCompletionID string      `json:"source_completion_id"`
	Existing           bool        `json:"existing"`
	Entry              LedgerEntry `json:"entry"`
}
type OnboardingReceipt struct {
	BatchID           string             `json:"batch_id"`
	CompletionID      string             `json:"completion_id"`
	Scope             Scope              `json:"scope"`
	EventKind         string             `json:"event_kind"`
	PolicyID          string             `json:"policy_id"`
	PolicyFingerprint string             `json:"policy_fingerprint"`
	WelcomeState      string             `json:"welcome_state"`
	ReferralState     string             `json:"referral_state"`
	Credits           []OnboardingCredit `json:"credits"`
	CreatedAt         time.Time          `json:"created_at"`
}
