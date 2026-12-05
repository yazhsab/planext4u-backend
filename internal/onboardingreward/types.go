// Package onboardingreward authorizes registration and onboarding bonuses from
// server identity facts and dual-approved policy. It never treats optional
// tracking permissions, an operator success flag, or a client point amount as
// reward authority.
package onboardingreward

import (
	"errors"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid registration reward request")
	ErrForbidden   = errors.New("registration reward action forbidden")
	ErrUnavailable = errors.New("registration reward authority unavailable")
	ErrDisabled    = errors.New("registration rewards are not configured")
	ErrIneligible  = errors.New("registration reward is not eligible")
	ErrConflict    = errors.New("registration reward revision or replay conflict")
	ErrPending     = errors.New("registration reward recovery pending")
)

const PublishPolicy = "PUBLISH_REGISTRATION_REWARD_POLICY"
const Registration = "REGISTRATION"
const Onboarding = "ONBOARDING"

type Authorization struct{ ChangeID, TenantID, Country, RequestedBy, ApprovedBy, Reason string }
type PolicyInput struct {
	ExpectedRevision              int64     `json:"expected_revision"`
	Version                       string    `json:"version"`
	Active                        bool      `json:"active"`
	EligibleCreatedFrom           time.Time `json:"eligible_created_from"`
	WelcomePoints                 int64     `json:"welcome_points"`
	ReferralSenderPoints          int64     `json:"referral_sender_points"`
	ReferralRecipientPoints       int64     `json:"referral_recipient_points"`
	WelcomeExpirySeconds          int64     `json:"welcome_expiry_seconds"`
	ReferralExpirySeconds         int64     `json:"referral_expiry_seconds"`
	WelcomeDeviceAccountLimit     int64     `json:"welcome_device_account_limit"`
	RequireDistinctReferralDevice bool      `json:"require_distinct_referral_device"`
}
type Policy struct {
	PolicyInput
	ID          string    `json:"id"`
	Revision    int64     `json:"revision"`
	ChangeID    string    `json:"change_id"`
	PublishedAt time.Time `json:"published_at"`
}
type Workspace struct {
	Country    string    `json:"country"`
	Configured bool      `json:"configured"`
	Policy     *Policy   `json:"policy,omitempty"`
	SnapshotAt time.Time `json:"snapshot_at"`
}

// ProgramTerms is the customer-facing projection of the verified current policy.
// Administrative approvals, fingerprints, device identifiers and peer accounts
// never leave the policy owner. These potential awards are not wallet receipts.
type ProgramTerms struct {
	Version                       string    `json:"version"`
	Revision                      int64     `json:"revision"`
	PublishedAt                   time.Time `json:"published_at"`
	EligibleCreatedFrom           time.Time `json:"eligible_created_from"`
	WelcomePoints                 int64     `json:"welcome_points"`
	ReferralSenderPoints          int64     `json:"referral_sender_points"`
	ReferralRecipientPoints       int64     `json:"referral_recipient_points"`
	WelcomeExpirySeconds          int64     `json:"welcome_expiry_seconds"`
	ReferralExpirySeconds         int64     `json:"referral_expiry_seconds"`
	WelcomeDeviceAccountLimit     int64     `json:"welcome_device_account_limit"`
	RequireDistinctReferralDevice bool      `json:"require_distinct_referral_device"`
}

func programTerms(p Policy) *ProgramTerms {
	return &ProgramTerms{
		Version: p.Version, Revision: p.Revision, PublishedAt: p.PublishedAt,
		EligibleCreatedFrom: p.EligibleCreatedFrom, WelcomePoints: p.WelcomePoints,
		ReferralSenderPoints: p.ReferralSenderPoints, ReferralRecipientPoints: p.ReferralRecipientPoints,
		WelcomeExpirySeconds: p.WelcomeExpirySeconds, ReferralExpirySeconds: p.ReferralExpirySeconds,
		WelcomeDeviceAccountLimit: p.WelcomeDeviceAccountLimit, RequireDistinctReferralDevice: p.RequireDistinctReferralDevice,
	}
}

// View contains only the current customer's outcome; device keys, peer identity
// references, consent evidence and private authorization snapshots stay internal.
type View struct {
	WelcomeState      string     `json:"welcome_state,omitempty"`
	ReferralState     string     `json:"referral_state,omitempty"`
	CompletionID      string     `json:"completion_id,omitempty"`
	EventKind         string     `json:"event_kind"`
	State             string     `json:"state"`
	WelcomePoints     int64      `json:"welcome_points"`
	ReferralPoints    int64      `json:"referral_points"`
	WelcomeExpiresAt  *time.Time `json:"welcome_expires_at,omitempty"`
	ReferralExpiresAt *time.Time `json:"referral_expires_at,omitempty"`
}
