package identity

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ConsentPolicyReader lets a caller validate through its already-held source
// transaction. It must not acquire a second connection from the same pool.
type ConsentPolicyReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// TrustedConsentRepository is an optional, scoped extension of Repository. A
// durable implementation checks current policy and session authority atomically
// with the consent append; the original Repository interface stays compatible.
type TrustedConsentRepository interface {
	RecordTrustedConsent(context.Context, TrustedIdentity, Consent, time.Time) (Consent, error)
}

func mandatoryConsent(purpose ConsentPurpose) bool {
	return purpose == ConsentTermsOfService || purpose == ConsentPrivacyPolicy
}

// ValidatePublishedConsent accepts only the exact current published account
// policy. Tracking and location permissions never become account requirements.
// Durable callers hold the tenant's commercialgeo lock through their commit.
func ValidatePublishedConsent(ctx context.Context, q ConsentPolicyReader, trusted TrustedIdentity, purpose ConsentPurpose, version string) error {
	if ctx == nil || q == nil || !validSafeIdentifier(trusted.TenantID, 128) || !validCountry(trusted.Country) || !mandatoryConsent(purpose) || !validSafeIdentifier(version, 64) {
		return ErrInvalidInput
	}
	var raw []byte
	var revision int64
	if err := q.QueryRow(ctx, `SELECT revision,document FROM configuration.snapshots WHERE tenant_id=$1 AND country=$2`, trusted.TenantID, trusted.Country).Scan(&revision, &raw); err != nil {
		return errors.Join(ErrProviderUnavailable, err)
	}
	var document struct {
		TenantID string `json:"tenant_id"`
		Country  string `json:"country"`
		Policies []struct {
			Purpose string `json:"purpose"`
			Version string `json:"policy_version"`
		} `json:"consent_policies"`
	}
	if json.Unmarshal(raw, &document) != nil || revision < 1 || document.TenantID != trusted.TenantID || document.Country != trusted.Country || document.Policies == nil {
		return ErrProviderUnavailable
	}
	found := false
	for _, policy := range document.Policies {
		if policy.Purpose == string(purpose) {
			if found || policy.Version != version {
				return ErrInvalidInput
			}
			found = true
		}
	}
	if !found {
		return ErrInvalidInput
	}
	return nil
}
