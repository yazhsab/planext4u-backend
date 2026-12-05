//go:build integration

package onboardingreward

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/identity"
)

func TestPostgresRegistrationRewardProgramTermsAreCurrentPrivateAndReadOnly(t *testing.T) {
	ctx, root := rewardDatabase(t)
	f := newRewardFixture(t, ctx, root)
	beforePolicy := f.exchange(t, "terms-before-policy")
	h, e := NewHandler(f.service)
	if e != nil {
		t.Fatal(e)
	}
	read := func(a identity.TrustedIdentity, want int) (Status, map[string]json.RawMessage) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/v1/me/onboarding-rewards", nil)
		r.Header.Set("X-Planext4u-Tenant", a.TenantID)
		r.Header.Set("X-Planext4u-Country", a.Country)
		r.Header.Set("X-Planext4u-Subject", a.Subject)
		r.Header.Set("X-Planext4u-Session", a.Session)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("unexpected private status response", w.Code, w.Body.String())
		}
		var fields map[string]json.RawMessage
		if e := json.Unmarshal(w.Body.Bytes(), &fields); e != nil {
			t.Fatal(e)
		}
		for _, private := range []string{"change_id", "requested_by", "approved_by", "fingerprint", "device_hash", "device_reference", "referrer_identity_id", "signing_key"} {
			if strings.Contains(w.Body.String(), `"`+private+`"`) {
				t.Fatal("private authority escaped", private)
			}
		}
		var out Status
		if want == http.StatusOK {
			if e := json.Unmarshal(w.Body.Bytes(), &out); e != nil || out.SnapshotAt.IsZero() || out.Country != "IN" {
				t.Fatal("missing scoped observation time", out, e)
			}
		} else if fields["program"] != nil || fields["registration"] != nil {
			t.Fatal("failed status exposed account data")
		}
		return out, fields
	}
	t.Run("no-policy-no-invented-terms", func(t *testing.T) {
		out, fields := read(beforePolicy, http.StatusOK)
		if out.Configured || out.Program != nil || fields["program"] != nil {
			t.Fatal("unconfigured program exposed terms", out)
		}
	})
	f.publish(t)
	customer := f.exchange(t, "terms-current-customer")
	var original Status
	t.Run("current-verified-projection-without-credit", func(t *testing.T) {
		out, fields := read(customer, http.StatusOK)
		original = out
		p := out.Program
		if !out.Configured || p == nil || p.Version != "synthetic-v1" || p.Revision != 1 || p.PublishedAt.IsZero() || p.EligibleCreatedFrom.Before(p.PublishedAt) || p.WelcomePoints != 10 || p.ReferralSenderPoints != 20 || p.ReferralRecipientPoints != 30 || p.WelcomeExpirySeconds != 86400 || p.ReferralExpirySeconds != 172800 || p.WelcomeDeviceAccountLimit != 1 || !p.RequireDistinctReferralDevice {
			t.Fatal("current public terms mismatch", out)
		}
		var terms map[string]json.RawMessage
		if e := json.Unmarshal(fields["program"], &terms); e != nil || len(terms) != 11 {
			t.Fatal("unexpected public terms shape", terms, e)
		}
		read(customer, http.StatusOK)
		f.balance(t, customer, 0)
		f.count(t, "wallet.registration_reward_claims", customer, 0)
		var completions int
		if e := root.QueryRow(ctx, `SELECT count(*) FROM identity.registration_reward_completions WHERE tenant_id=$1 AND identity_id=$2`, customer.TenantID, customer.Subject).Scan(&completions); e != nil || completions != 0 {
			t.Fatal("terms read created reward authority", completions, e)
		}
	})
	t.Run("mismatched-policy-head-fails-closed", func(t *testing.T) {
		if _, e := root.Exec(ctx, `UPDATE configuration.registration_reward_heads SET revision=revision+1 WHERE tenant_id=$1 AND country='IN'`, f.tenant); e != nil {
			t.Fatal(e)
		}
		read(customer, http.StatusServiceUnavailable)
		if _, e := root.Exec(ctx, `UPDATE configuration.registration_reward_heads SET revision=revision-1 WHERE tenant_id=$1 AND country='IN'`, f.tenant); e != nil {
			t.Fatal(e)
		}
	})
	if original.Program == nil {
		t.Fatal("initial terms were not observed")
	}
	f.consent(t, customer)
	award, e := f.service.Register(ctx, customer)
	if e != nil || award.State != "SETTLED" || award.WelcomePoints != 10 || award.WelcomeExpiresAt == nil {
		t.Fatal("original award not confirmed", award, e)
	}
	f.input.WelcomePoints = 77
	f.input.WelcomeExpirySeconds = 3 * 86400
	f.input.Version = "synthetic-v2"
	f.publish(t)
	t.Run("new-terms-do-not-rewrite-original-award", func(t *testing.T) {
		out, _ := read(customer, http.StatusOK)
		if out.Program == nil || out.Program.Revision != 2 || out.Program.WelcomePoints != 77 || out.Program.WelcomeExpirySeconds != 3*86400 || !out.Program.EligibleCreatedFrom.Equal(original.Program.EligibleCreatedFrom) || out.Registration.WelcomePoints != 10 || out.Registration.WelcomeExpiresAt == nil || !out.Registration.WelcomeExpiresAt.Equal(*award.WelcomeExpiresAt) {
			t.Fatal("current terms overwrote receipt", out)
		}
		f.balance(t, customer, 10)
		f.count(t, "wallet.registration_reward_claims", customer, 1)
	})
	f.input.Active = false
	f.input.Version = "synthetic-disabled"
	f.publish(t)
	t.Run("disabled-program-keeps-original-receipt-only", func(t *testing.T) {
		out, fields := read(customer, http.StatusOK)
		if out.Configured || out.Program != nil || fields["program"] != nil || out.Registration.WelcomePoints != 10 || out.Registration.WelcomeExpiresAt == nil || !out.Registration.WelcomeExpiresAt.Equal(*award.WelcomeExpiresAt) {
			t.Fatal("disabled terms promised awards or discarded history", out)
		}
		f.balance(t, customer, 10)
	})
	t.Run("replaced-or-revoked-session-exposes-no-terms", func(t *testing.T) {
		bad := customer
		bad.TenantID = uuid.NewString()
		read(bad, http.StatusConflict)
		bad = customer
		bad.Country = "NG"
		read(bad, http.StatusConflict)
		if _, e := root.Exec(ctx, `UPDATE identity.sessions SET revoked_at=$2 WHERE id=$1`, customer.Session, time.Now().UTC()); e != nil {
			t.Fatal(e)
		}
		read(customer, http.StatusForbidden)
	})
}
