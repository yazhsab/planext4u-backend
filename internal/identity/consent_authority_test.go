package identity

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

type consentPolicyRow struct {
	revision int64
	raw      []byte
	err      error
}

func (r consentPolicyRow) Scan(values ...any) error {
	if r.err != nil {
		return r.err
	}
	*values[0].(*int64), *values[1].(*[]byte) = r.revision, r.raw
	return nil
}

type consentPolicyQuery struct {
	row   consentPolicyRow
	calls int
}

func (q *consentPolicyQuery) QueryRow(context.Context, string, ...any) pgx.Row {
	q.calls++
	return q.row
}

func TestPublishedMandatoryConsentBindsExactCurrentScopeAndVersion(t *testing.T) {
	trusted := TrustedIdentity{TenantID: "tenant-synthetic", Country: "IN"}
	policy := func(purpose, version string) map[string]any {
		return map[string]any{"purpose": purpose, "policy_version": version}
	}
	document := map[string]any{"tenant_id": trusted.TenantID, "country": trusted.Country, "consent_policies": []any{policy("TERMS_OF_SERVICE", "terms-v2"), policy("ANALYTICS", "optional-v1")}}
	for _, test := range []struct {
		name     string
		patch    map[string]any
		revision int64
		version  string
		want     error
	}{
		{name: "current", revision: 2, version: "terms-v2"},
		{name: "old-version", revision: 2, version: "terms-v1", want: ErrInvalidInput},
		{name: "foreign-country", revision: 2, version: "terms-v2", patch: map[string]any{"country": "NG"}, want: ErrProviderUnavailable},
		{name: "foreign-tenant", revision: 2, version: "terms-v2", patch: map[string]any{"tenant_id": "other-tenant"}, want: ErrProviderUnavailable},
		{name: "unpublished", revision: 0, version: "terms-v2", want: ErrProviderUnavailable},
		{name: "missing-array", revision: 2, version: "terms-v2", patch: map[string]any{"consent_policies": nil}, want: ErrProviderUnavailable},
		{name: "removed-purpose", revision: 2, version: "terms-v2", patch: map[string]any{"consent_policies": []any{policy("ANALYTICS", "optional-v1")}}, want: ErrInvalidInput},
		{name: "duplicate-purpose", revision: 2, version: "terms-v2", patch: map[string]any{"consent_policies": []any{policy("TERMS_OF_SERVICE", "terms-v2"), policy("TERMS_OF_SERVICE", "terms-v2")}}, want: ErrInvalidInput},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := map[string]any{}
			for key, field := range document {
				value[key] = field
			}
			for key, field := range test.patch {
				value[key] = field
			}
			raw, _ := json.Marshal(value)
			q := &consentPolicyQuery{row: consentPolicyRow{revision: test.revision, raw: raw}}
			err := ValidatePublishedConsent(context.Background(), q, trusted, ConsentTermsOfService, test.version)
			if !errors.Is(err, test.want) {
				t.Fatal("published authority result", err, "want", test.want)
			}
		})
	}
	for _, purpose := range []ConsentPurpose{ConsentAnalytics, ConsentMarketing, ConsentLocationServiceability, ConsentLocationDelivery} {
		q := &consentPolicyQuery{}
		if err := ValidatePublishedConsent(context.Background(), q, trusted, purpose, "optional-v1"); !errors.Is(err, ErrInvalidInput) || q.calls != 0 {
			t.Fatal("optional purpose treated as mandatory", purpose, err, q.calls)
		}
	}
	outage := errors.New("synthetic read failure")
	q := &consentPolicyQuery{row: consentPolicyRow{err: outage}}
	if err := ValidatePublishedConsent(context.Background(), q, trusted, ConsentPrivacyPolicy, "privacy-v1"); !errors.Is(err, ErrProviderUnavailable) || !errors.Is(err, outage) {
		t.Fatal("read outage lost its cause or looked like a policy denial", err)
	}
}

type trustedConsentCapture struct {
	Repository
	trusted TrustedIdentity
	calls   int
}

func (r *trustedConsentCapture) RecordTrustedConsent(ctx context.Context, trusted TrustedIdentity, consent Consent, now time.Time) (Consent, error) {
	r.trusted, r.calls = trusted, r.calls+1
	return r.Repository.RecordConsent(ctx, trusted.Subject, consent, now)
}

func TestConsentServiceUsesAtomicTrustedRepositoryAndPostcommitObserver(t *testing.T) {
	f := newServiceFixture(t)
	auth := f.exchange(t, "synthetic-scoped-consent", "synthetic-consent-device")
	trusted := trustedFor(auth)
	repository := &trustedConsentCapture{Repository: f.repository}
	f.service.repository = repository
	f.service.SetRequiredConsentValidator(func(context.Context, TrustedIdentity, ConsentPurpose, string) error {
		t.Fatal("atomic repository used an earlier independent validation query")
		return ErrProviderUnavailable
	})
	observed := 0
	f.service.SetRewardObserver(func(ctx context.Context, actor TrustedIdentity, _ bool) {
		rows, err := f.repository.ListConsents(ctx, actor.Subject)
		if err != nil || len(rows) != 1 || rows[0].Purpose != ConsentTermsOfService {
			t.Fatal("observer preceded the actual append", rows, err)
		}
		observed++
	})
	if _, err := f.service.RecordConsent(context.Background(), trusted, ConsentUpdate{Purpose: ConsentTermsOfService, Granted: true, PolicyVersion: "terms-v1"}); err != nil {
		t.Fatal(err)
	}
	if repository.calls != 1 || repository.trusted != trusted || observed != 1 {
		t.Fatal("trusted scope/session or observer was lost", repository.calls, repository.trusted, observed)
	}
}
