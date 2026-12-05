package onboardingreward

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/identity"
)

type consentRequirement struct {
	Purpose       string `json:"purpose"`
	PolicyVersion string `json:"policy_version"`
	EvidenceID    string `json:"evidence_id,omitempty"`
}
type rowReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func currentConsentRequirements(ctx context.Context, q rowReader, tenant, country string) ([]consentRequirement, error) {
	var raw []byte
	var revision int64
	if e := q.QueryRow(ctx, `SELECT revision,document FROM configuration.snapshots WHERE tenant_id=$1 AND country=$2`, tenant, country).Scan(&revision, &raw); e != nil {
		if errors.Is(e, pgx.ErrNoRows) {
			return nil, ErrUnavailable
		}
		return nil, e
	}
	var document struct {
		TenantID string `json:"tenant_id"`
		Country  string `json:"country"`
		Policies []struct {
			Purpose  string `json:"purpose"`
			Version  string `json:"policy_version"`
			Required bool   `json:"required"`
		} `json:"consent_policies"`
	}
	if json.Unmarshal(raw, &document) != nil || revision < 1 || document.TenantID != tenant || document.Country != country || document.Policies == nil {
		return nil, ErrUnavailable
	}
	out := []consentRequirement{}
	seen := map[string]bool{}
	for _, p := range document.Policies {
		if !p.Required {
			continue
		}
		// Refusing a malformed published requirement is different from requiring an
		// optional tracking permission. These purposes can never unlock an award.
		if p.Purpose != string(identity.ConsentTermsOfService) && p.Purpose != string(identity.ConsentPrivacyPolicy) {
			return nil, ErrUnavailable
		}
		if seen[p.Purpose] || !regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`).MatchString(p.Version) {
			return nil, ErrUnavailable
		}
		seen[p.Purpose] = true
		out = append(out, consentRequirement{Purpose: p.Purpose, PolicyVersion: p.Version})
	}
	return out, nil
}
func (s *PolicyService) ValidateRequiredConsent(ctx context.Context, trusted identity.TrustedIdentity, purpose identity.ConsentPurpose, version string) error {
	return identity.ValidatePublishedConsent(ctx, s.pool, trusted, purpose, version)
}

// RequiredConsentReady checks the read contract used even when rewards are off.
// It deliberately requires no administrator policy-publication privileges.
func (s *PolicyService) RequiredConsentReady(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT tenant_id,country,revision,document FROM configuration.snapshots LIMIT 0`)
	if err != nil {
		return errors.Join(ErrUnavailable, err)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return errors.Join(ErrUnavailable, err)
	}
	return nil
}
