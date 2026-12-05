// Package ownerauthority validates provider-attested ownership identity before
// Homes publication. Identity documents remain in the configured hosted flow.
package ownerauthority

import (
	"context"
	"errors"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid owner verification request")
	ErrForbidden   = errors.New("owner verification access denied")
	ErrNotFound    = errors.New("owner verification not found")
	ErrConflict    = errors.New("owner verification command conflict")
	ErrUnavailable = errors.New("owner verification provider unavailable")
)

type Scope struct{ TenantID, Country, Subject string }
type Session struct {
	ID            string     `json:"id"`
	Status        string     `json:"status"`
	ContinueURL   string     `json:"continue_url,omitempty"`
	ExpiresAt     time.Time  `json:"expires_at"`
	VerifiedUntil *time.Time `json:"verified_until,omitempty"`
	Reference     string     `json:"reference,omitempty"`
	UpdatedAt     time.Time  `json:"updated_at"`
}
type Record struct {
	Scope                                              Scope
	ID, NameFingerprint, ProviderID, Status, Reference string
	ExpiresAt, CreatedAt, UpdatedAt                    time.Time
	VerifiedUntil                                      *time.Time
	Revision                                           int64
}

// Result is confined to the trusted bridge. Its legal name is checked in memory
// and immediately discarded; clients never receive the provider result.
type Result struct {
	ProviderID           string     `json:"provider_id"`
	SessionID            string     `json:"session_id"`
	TenantID             string     `json:"tenant_id"`
	Country              string     `json:"country"`
	SubjectID            string     `json:"subject_id"`
	Status               string     `json:"status"`
	ContinueURL          string     `json:"continue_url,omitempty"`
	ExpiresAt            time.Time  `json:"expires_at"`
	VerifiedUntil        *time.Time `json:"verified_until,omitempty"`
	AttestationReference string     `json:"attestation_reference,omitempty"`
	LegalName            string     `json:"legal_name,omitempty"`
	NameMatched          bool       `json:"name_matched"`
}
type Provider interface {
	Start(context.Context, Scope, string, string) (Result, error)
	Status(context.Context, Scope, string, string) (Result, error)
}
type Repository interface {
	Ready(context.Context) error
	Create(context.Context, Record) error
	Get(context.Context, Scope, string) (Record, error)
	Current(context.Context, Scope) (Record, error)
	Save(context.Context, Record, int64) error
	Checked(context.Context, Scope, string, time.Time) error
	Expire(context.Context, time.Time, int) (int, error)
	Candidates(context.Context, time.Time, int) ([]Record, error)
}
