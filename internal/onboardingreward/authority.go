package onboardingreward

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type completionTerms struct {
	RegistrationSessionID    string               `json:"registration_session_id"`
	RegistrationDeviceDigest string               `json:"registration_device_digest"`
	Version                  string               `json:"version"`
	ID                       string               `json:"id"`
	Scope                    wallet.Scope         `json:"scope"`
	EventKind                string               `json:"event_kind"`
	SessionID                string               `json:"session_id"`
	SessionAuthenticatedAt   time.Time            `json:"session_authenticated_at"`
	SessionExpiresAt         time.Time            `json:"session_expires_at"`
	SessionDeviceDigest      string               `json:"session_device_digest"`
	PrivateDeviceHash        string               `json:"private_device_hash"`
	SigningKeyID             string               `json:"signing_key_id"`
	EnrollmentObservedAt     time.Time            `json:"enrollment_observed_at"`
	RegisteredAt             time.Time            `json:"registered_at"`
	OccurredAt               time.Time            `json:"occurred_at"`
	Policy                   Policy               `json:"policy"`
	PolicyFingerprint        string               `json:"policy_fingerprint"`
	Consents                 []consentRequirement `json:"consents"`
	Referrer                 *wallet.Scope        `json:"referrer,omitempty"`
	ReferralCode             string               `json:"referral_code,omitempty"`
	ReferralAppliedAt        *time.Time           `json:"referral_applied_at,omitempty"`
}
type subjectFact struct {
	firstSession                string
	created                     time.Time
	disabled                    *time.Time
	customer, profile, deletion bool
	country                     string
	registered                  *time.Time
	enrolled                    *time.Time
}

func subject(ctx context.Context, q rowReader, scope wallet.Scope) (subjectFact, error) {
	var v subjectFact
	e := q.QueryRow(ctx, `SELECT created_at,disabled_at,is_customer,profile_complete,deletion_effective,COALESCE(registration_country,''),registered_at,COALESCE(first_session_id,''),enrollment_observed_at FROM identity.registration_reward_subject_authority WHERE tenant_id=$1 AND identity_id=$2`, scope.TenantID, scope.CustomerID).Scan(&v.created, &v.disabled, &v.customer, &v.profile, &v.deletion, &v.country, &v.registered, &v.firstSession, &v.enrolled)
	if errors.Is(e, pgx.ErrNoRows) {
		return v, ErrIneligible
	}
	return v, e
}

type sessionFact struct {
	device       string
	auth, expiry time.Time
	revoked      *time.Time
}

func session(ctx context.Context, q rowReader, scope wallet.Scope, id string) (sessionFact, error) {
	var v sessionFact
	e := q.QueryRow(ctx, `SELECT device_reference,authenticated_at,refresh_expires_at,revoked_at FROM identity.registration_reward_session_authority WHERE id=$1 AND tenant_id=$2 AND identity_id=$3 AND country=$4`, id, scope.TenantID, scope.CustomerID, scope.Country).Scan(&v.device, &v.auth, &v.expiry, &v.revoked)
	if errors.Is(e, pgx.ErrNoRows) {
		return v, ErrIneligible
	}
	return v, e
}
func currentPolicySnapshot(ctx context.Context, q rowReader, scope wallet.Scope) (Policy, string, error) {
	var raw []byte
	var active bool
	var fp, id, version, changeID string
	var published time.Time
	var cutoff, storedCutoff time.Time
	var revision, storedRevision int64
	e := q.QueryRow(ctx, `SELECT p.snapshot,p.fingerprint,h.active,h.eligible_created_from,p.id::text,p.revision,p.eligible_created_from,h.revision,p.version,p.change_id,p.published_at FROM configuration.registration_reward_heads h JOIN configuration.registration_reward_policies p ON p.id=h.policy_id AND p.tenant_id=h.tenant_id AND p.country=h.country WHERE h.tenant_id=$1 AND h.country=$2`, scope.TenantID, scope.Country).Scan(&raw, &fp, &active, &cutoff, &id, &storedRevision, &storedCutoff, &revision, &version, &changeID, &published)
	if e != nil {
		return Policy{}, "", e
	}
	var p Policy
	if json.Unmarshal(raw, &p) != nil || !validPolicy(p.PolicyInput) || p.ID != id || p.Version != version || p.ChangeID != changeID || !p.PublishedAt.Equal(published) || p.Revision != storedRevision || p.Revision != revision || p.Revision < 1 || p.ExpectedRevision != p.Revision-1 || hash(p) != fp || !cutoff.Equal(p.EligibleCreatedFrom) || !storedCutoff.Equal(cutoff) || p.Active != active {
		return p, "", ErrUnavailable
	}
	return p, fp, nil
}
func currentPolicy(ctx context.Context, q rowReader, scope wallet.Scope) (Policy, string, error) {
	p, fp, e := currentPolicySnapshot(ctx, q, scope)
	if errors.Is(e, pgx.ErrNoRows) {
		return p, "", ErrDisabled
	}
	if e != nil {
		return p, "", e
	}
	if !p.Active {
		return p, "", ErrDisabled
	}
	return p, fp, nil
}

func currentConsentEvidence(ctx context.Context, q rowReader, scope wallet.Scope, at time.Time) ([]consentRequirement, error) {
	reqs, e := currentConsentRequirements(ctx, q, scope.TenantID, scope.Country)
	if e != nil {
		return nil, e
	}
	for i := range reqs {
		var evidence, version string
		var granted bool
		var recorded time.Time
		e = q.QueryRow(ctx, `SELECT evidence_id,granted,policy_version,recorded_at FROM identity.registration_reward_consent_authority WHERE identity_id=$1 AND purpose=$2 ORDER BY version DESC LIMIT 1`, scope.CustomerID, reqs[i].Purpose).Scan(&evidence, &granted, &version, &recorded)
		if errors.Is(e, pgx.ErrNoRows) || e == nil && (!granted || version != reqs[i].PolicyVersion || recorded.After(at)) {
			return nil, ErrIneligible
		}
		if e != nil {
			return nil, e
		}
		reqs[i].EvidenceID = evidence
	}
	return reqs, nil
}
func ensureRegistration(ctx context.Context, tx pgx.Tx, scope wallet.Scope) error {
	_, e := tx.Exec(ctx, `INSERT INTO identity.registration_reward_registrations(tenant_id,identity_id,country,first_session_id,registered_at,enrollment_observed_at,authenticated_at)
 SELECT i.tenant_id,i.id,s.country,s.id,i.created_at,i.created_at,s.authenticated_at FROM identity.identities i
 CROSS JOIN LATERAL(SELECT x.id,x.country,x.authenticated_at FROM identity.sessions x WHERE x.identity_id=i.id AND x.tenant_id=i.tenant_id ORDER BY x.authenticated_at,x.id LIMIT 1)s
 WHERE i.id=$1 AND i.tenant_id=$2 AND i.disabled_at IS NULL AND s.country IN('IN','NG') AND EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role='CUSTOMER') ON CONFLICT(tenant_id,identity_id) DO NOTHING`, scope.CustomerID, scope.TenantID)
	return e
}

// WalletAuthority verifies a sealed completion plus original and current source
// facts inside the wallet's own transaction. It does not borrow another pool.
func WalletAuthority(options Keys) (wallet.OnboardingAuthority, error) {
	keys, e := loadKeys(options)
	if e != nil {
		return nil, e
	}
	return func(ctx context.Context, tx pgx.Tx, id string) (wallet.OnboardingGrant, error) {
		var t completionTerms
		var raw []byte
		var seal, tenant, customer, country, kind, sessionID string
		var occurred time.Time
		e := tx.QueryRow(ctx, `SELECT authorized_terms,authority_seal,tenant_id,identity_id,country,event_kind,session_id,created_at FROM identity.registration_reward_completion_authority WHERE id=$1`, id).Scan(&raw, &seal, &tenant, &customer, &country, &kind, &sessionID, &occurred)
		if errors.Is(e, pgx.ErrNoRows) {
			return wallet.OnboardingGrant{}, ErrIneligible
		}
		if e != nil {
			return wallet.OnboardingGrant{}, e
		}
		if !decode(raw, &t) || t.Version != "registration-reward-v1" || t.ID != id || t.Scope != (wallet.Scope{TenantID: tenant, Country: country, CustomerID: customer}) || t.EventKind != kind || t.SessionID != sessionID || !t.OccurredAt.Equal(occurred) || !keys.verify(t, seal) {
			return wallet.OnboardingGrant{}, ErrIneligible
		}
		if e = scopeLock(ctx, tx, tenant, false); e != nil {
			return wallet.OnboardingGrant{}, e
		}
		var now time.Time
		if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
			return wallet.OnboardingGrant{}, e
		}
		if !validID(tenant) || !validID(customer) || !validCountry(country) || (kind != Registration && kind != Onboarding) || t.OccurredAt.After(now) || len(t.PrivateDeviceHash) != 64 {
			return wallet.OnboardingGrant{}, ErrIneligible
		}
		// The current head may suspend issuance, but never reprices an already
		// authorized version or renews its original expiration window.
		_, _, e = currentPolicy(ctx, tx, t.Scope)
		if e != nil {
			return wallet.OnboardingGrant{}, e
		}
		var original []byte
		var originalFP string
		e = tx.QueryRow(ctx, `SELECT snapshot,fingerprint FROM configuration.registration_reward_policies WHERE id=$1 AND tenant_id=$2 AND country=$3`, t.Policy.ID, tenant, country).Scan(&original, &originalFP)
		if e != nil {
			return wallet.OnboardingGrant{}, e
		}
		var p Policy
		if json.Unmarshal(original, &p) != nil || !validPolicy(p.PolicyInput) || !p.Active || hash(p) != originalFP || originalFP != t.PolicyFingerprint || hash(t.Policy) != originalFP {
			return wallet.OnboardingGrant{}, ErrIneligible
		}
		subj, e := subject(ctx, tx, t.Scope)
		if e != nil {
			return wallet.OnboardingGrant{}, e
		}
		if subj.disabled != nil || subj.deletion || !subj.customer || subj.country != country || subj.registered == nil || !subj.created.Equal(t.RegisteredAt) || !subj.registered.Equal(t.RegisteredAt) || (subj.enrolled == nil || !subj.enrolled.Equal(t.EnrollmentObservedAt) || t.EnrollmentObservedAt.Before(p.EligibleCreatedFrom) || t.EnrollmentObservedAt.After(t.OccurredAt)) || t.RegisteredAt.After(t.OccurredAt) || kind == Onboarding && !subj.profile {
			return wallet.OnboardingGrant{}, ErrIneligible
		}
		if t.RegistrationSessionID != subj.firstSession {
			return wallet.OnboardingGrant{}, ErrIneligible
		}
		first, e := session(ctx, tx, t.Scope, t.RegistrationSessionID)
		if e != nil {
			return wallet.OnboardingGrant{}, e
		}
		if digest(first.device) != t.RegistrationDeviceDigest || first.auth.After(t.OccurredAt) {
			return wallet.OnboardingGrant{}, ErrIneligible
		}
		sess, e := session(ctx, tx, t.Scope, t.SessionID)
		if e != nil {
			return wallet.OnboardingGrant{}, e
		}
		if digest(sess.device) != t.SessionDeviceDigest || !sess.auth.Equal(t.SessionAuthenticatedAt) || !sess.expiry.Equal(t.SessionExpiresAt) || sess.auth.After(t.OccurredAt) || !t.OccurredAt.Before(sess.expiry) || (sess.revoked != nil && !sess.revoked.After(t.OccurredAt)) {
			return wallet.OnboardingGrant{}, ErrIneligible
		}
		for _, c := range t.Consents {
			var valid bool
			e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM identity.registration_reward_consent_authority WHERE evidence_id=$1 AND identity_id=$2 AND purpose=$3 AND policy_version=$4 AND granted AND recorded_at<=$5)`, c.EvidenceID, customer, c.Purpose, c.PolicyVersion, t.OccurredAt).Scan(&valid)
			if e != nil {
				return wallet.OnboardingGrant{}, e
			}
			if !valid {
				return wallet.OnboardingGrant{}, ErrIneligible
			}
		}
		if _, e = currentConsentEvidence(ctx, tx, t.Scope, now); e != nil {
			return wallet.OnboardingGrant{}, e
		}
		grant := wallet.OnboardingGrant{CompletionID: id, Scope: t.Scope, EventKind: kind, PolicyID: p.ID, PolicyFingerprint: originalFP, OccurredAt: t.OccurredAt, WelcomePoints: p.WelcomePoints, WelcomeExpiresAt: t.OccurredAt.Add(time.Duration(p.WelcomeExpirySeconds) * time.Second), WelcomeDeviceAccountLimit: p.WelcomeDeviceAccountLimit, PrivateDeviceHash: t.PrivateDeviceHash, RequireDistinctReferralDevice: p.RequireDistinctReferralDevice}
		if kind == Onboarding && t.Referrer != nil && p.ReferralSenderPoints > 0 {
			if !validID(t.Referrer.CustomerID) || t.Referrer.TenantID != tenant || t.Referrer.Country != country || t.Referrer.CustomerID == customer || t.ReferralAppliedAt == nil || t.ReferralAppliedAt.After(t.OccurredAt) {
				return wallet.OnboardingGrant{}, ErrIneligible
			}
			var referrer, code string
			var applied time.Time
			e = tx.QueryRow(ctx, `SELECT referrer_identity_id::text,referral_code,applied_at FROM wallet.registration_referral_attribution WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND referrer_tenant_id=$1 AND referrer_country=$2`, tenant, country, customer).Scan(&referrer, &code, &applied)
			if errors.Is(e, pgx.ErrNoRows) {
				return wallet.OnboardingGrant{}, ErrIneligible
			}
			if e != nil {
				return wallet.OnboardingGrant{}, e
			}
			if referrer != t.Referrer.CustomerID || code != t.ReferralCode || !applied.Equal(*t.ReferralAppliedAt) {
				return wallet.OnboardingGrant{}, ErrIneligible
			}
			peer, e := subject(ctx, tx, *t.Referrer)
			if e != nil {
				return wallet.OnboardingGrant{}, e
			}
			if peer.disabled != nil || peer.deletion || !peer.customer || !peer.created.Before(t.RegisteredAt) {
				return wallet.OnboardingGrant{}, ErrIneligible
			}
			var authenticated bool
			e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM identity.registration_reward_session_authority WHERE tenant_id=$1 AND country=$2 AND identity_id=$3 AND authenticated_at<=$4)`, tenant, country, referrer, t.RegisteredAt).Scan(&authenticated)
			if e != nil {
				return wallet.OnboardingGrant{}, e
			}
			if !authenticated {
				return wallet.OnboardingGrant{}, ErrIneligible
			}
			if p.RequireDistinctReferralDevice {
				var different bool
				e = tx.QueryRow(ctx, `SELECT identity.registration_reward_devices_distinct($1,$2,$3,$4,$5)`, tenant, country, customer, t.RegistrationSessionID, referrer).Scan(&different)
				if e != nil {
					return wallet.OnboardingGrant{}, e
				}
				if !different {
					return wallet.OnboardingGrant{}, ErrIneligible
				}
			}
			grant.Referrer = t.Referrer
			grant.ReferralSenderPoints = p.ReferralSenderPoints
			grant.ReferralRecipientPoints = p.ReferralRecipientPoints
			grant.ReferralExpiresAt = t.OccurredAt.Add(time.Duration(p.ReferralExpirySeconds) * time.Second)
		}
		return grant, nil
	}, nil
}
