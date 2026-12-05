//go:build integration

package social

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func creatorTermsRequest(t *testing.T, f *creatorFixture, a Actor, method, path, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	handler, err := NewHandler(f.s)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	for name, value := range map[string]string{
		"X-Planext4u-Tenant": a.TenantID, "X-Planext4u-Country": a.Country,
		"X-Planext4u-Subject": a.Subject, "X-Planext4u-Session": a.SessionID,
		"X-Planext4u-Device": a.DeviceReference, "X-Planext4u-Roles": "CUSTOMER",
		"Idempotency-Key": key,
	} {
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func readCreatorTerms(t *testing.T, f *creatorFixture) CreatorEligibility {
	t.Helper()
	response := creatorTermsRequest(t, f, f.creator, http.MethodGet, "/v1/social/creator-rewards/eligibility", "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("eligibility status %d: %s", response.Code, response.Body.String())
	}
	var out CreatorEligibility
	if err := json.Unmarshal(response.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"device_hash", "device_ciphertext", "session_id", "requested_by", "approved_by", "telemetry_retention_days", "view_session_ttl_seconds"} {
		if strings.Contains(response.Body.String(), `"`+forbidden+`"`) {
			t.Fatal("private or operational field escaped", forbidden)
		}
	}
	return out
}

func TestPostgresCreatorProgramTermsAreScopedReadOnlyAndRevisionBound(t *testing.T) {
	f := newCreatorFixture(t)
	f.s.EnableCreatorRewards(false)
	disabled := readCreatorTerms(t, f)
	if disabled.Available || disabled.Program != nil || disabled.Eligible {
		t.Fatal("disabled runtime exposed an offer")
	}
	f.s.EnableCreatorRewards(true)
	empty := readCreatorTerms(t, f)
	if empty.Program != nil || empty.Available || empty.SnapshotAt == nil {
		t.Fatal("unconfigured program invented terms")
	}
	f.publish()
	t.Run("verified-rules-and-read-only-repeat", func(t *testing.T) {
		for i := 0; i < 2; i++ {
			out := readCreatorTerms(t, f)
			p := out.Program
			if !out.Available || !out.Eligible || p == nil || p.ID != f.policyID || p.Revision != 1 || p.MinimumViewSeconds != 1 || p.RewardExpirySeconds != 259200 || p.CreatorDailyPointsCap != 20 || p.DailyLimitTimezone != "UTC" || p.SubscriberConversion != "ACCEPTED_FOLLOW" || len(p.Rules) != 3 || out.SnapshotAt == nil || p.PublishedAt.After(*out.SnapshotAt) {
				t.Fatalf("invalid current terms: %+v", out)
			}
		}
		var writes int
		err := f.pool.QueryRow(f.ctx, `SELECT (SELECT count(*)FROM social.creator_reward_accounts WHERE tenant_id=$1)+(SELECT count(*)FROM social.creator_reward_enrollments WHERE tenant_id=$1)+(SELECT count(*)FROM social.creator_reward_claims WHERE tenant_id=$1)+(SELECT count(*)FROM social.reward_events WHERE tenant_id=$1)`, f.tenant).Scan(&writes)
		if err != nil || writes != 0 {
			t.Fatalf("GET wrote reward state: %d %v", writes, err)
		}
	})
	t.Run("other-scope-device-or-revoked-session-cannot-read-terms", func(t *testing.T) {
		otherTenant, otherCountry, otherSession, otherDevice := f.creator, f.creator, f.creator, f.creator
		otherTenant.TenantID = uuid.NewString()
		otherCountry.Country = "NG"
		otherSession.SessionID = "missing-session"
		otherDevice.DeviceReference = "missing-device"
		for _, actor := range []Actor{otherTenant, otherCountry, otherSession, otherDevice} {
			response := creatorTermsRequest(t, f, actor, http.MethodGet, "/v1/social/creator-rewards/eligibility", "", "")
			if response.Code != http.StatusForbidden || strings.Contains(response.Body.String(), `"program"`) {
				t.Fatalf("wrong scope escaped: %d", response.Code)
			}
		}
		actor := f.actors[7]
		if _, err := f.pool.Exec(f.ctx, `UPDATE identity.sessions SET revoked_at=$2 WHERE id=$1`, actor.SessionID, f.now()); err != nil {
			t.Fatal(err)
		}
		if response := creatorTermsRequest(t, f, actor, http.MethodGet, "/v1/social/creator-rewards/eligibility", "", ""); response.Code != http.StatusForbidden {
			t.Fatalf("revoked session: %d", response.Code)
		}
	})
	t.Run("approved-head-must-match-its-snapshot", func(t *testing.T) {
		var original []byte
		if err := f.pool.QueryRow(f.ctx, `SELECT snapshot FROM configuration.social_reward_policies WHERE id=$1 AND revision=1`, f.policyID).Scan(&original); err != nil {
			t.Fatal(err)
		}
		for _, patch := range []string{`jsonb_set(snapshot,'{id}',to_jsonb('` + uuid.NewString() + `'::text))`, `jsonb_set(snapshot,'{revision}','2'::jsonb)`, `snapshot || '{"unexpected_private_field":true}'::jsonb`} {
			if _, err := f.pool.Exec(f.ctx, `UPDATE configuration.social_reward_policies SET snapshot=`+patch+` WHERE id=$1 AND revision=1`, f.policyID); err != nil {
				t.Fatal(err)
			}
			response := creatorTermsRequest(t, f, f.creator, http.MethodGet, "/v1/social/creator-rewards/eligibility", "", "")
			if response.Code != http.StatusConflict || strings.Contains(response.Body.String(), `"program"`) {
				t.Fatalf("corrupt head: %d", response.Code)
			}
			if _, err := f.admin.CreatorPolicyWorkspace(f.ctx, f.tenant, "IN"); !errors.Is(err, ErrConflict) {
				t.Fatal("Admin accepted a mismatched approved policy", err)
			}
			if _, err := f.pool.Exec(f.ctx, `UPDATE configuration.social_reward_policies SET snapshot=$2 WHERE id=$1 AND revision=1`, f.policyID, original); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("terms-do-not-require-optional-analytics-consent", func(t *testing.T) {
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)VALUES($1,$2,'ANALYTICS',false,'terms-read-test',$3,2)`, uuid.NewString(), f.creator.Subject, f.now()); err != nil {
			t.Fatal(err)
		}
		out := readCreatorTerms(t, f)
		if out.Program == nil || !out.Available || out.Eligible || out.Reason != "CURRENT_SESSION_AND_ANALYTICS_CONSENT_REQUIRED" {
			t.Fatalf("analytics read boundary: %+v", out)
		}
	})
}

func TestPostgresCreatorCanLeaveDisabledOrMissingPolicyWithoutAnalytics(t *testing.T) {
	for _, scenario := range []string{"disabled", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			f := newCreatorFixture(t)
			f.publish()
			if _, _, err := f.s.EnrollCreatorRewards(f.ctx, f.creator, "original-enrollment", 0, true); err != nil {
				t.Fatal(err)
			}
			if scenario == "disabled" {
				f.policy.Enabled = false
				f.publish()
			} else {
				if _, err := f.pool.Exec(f.ctx, `DELETE FROM configuration.social_reward_policy_heads WHERE tenant_id=$1 AND country='IN'`, f.tenant); err != nil {
					t.Fatal(err)
				}
			}
			out := readCreatorTerms(t, f)
			if out.Available || out.Program != nil || !out.Enrollment.Enrolled || out.Enrollment.Revision != 1 {
				t.Fatalf("lost original membership: %+v", out)
			}
			if _, err := f.pool.Exec(f.ctx, `INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)VALUES($1,$2,'ANALYTICS',false,'leave-test',$3,2)`, uuid.NewString(), f.creator.Subject, f.now()); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				response := creatorTermsRequest(t, f, f.creator, http.MethodPut, "/v1/social/creator-rewards/enrollment", `{"expected_revision":1,"enrolled":false}`, "leave-inactive-program")
				var left CreatorEnrollment
				if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &left) != nil || left.Enrolled || left.Revision != 2 {
					t.Fatalf("leave failed: %d %s", response.Code, response.Body.String())
				}
				if i == 1 && response.Header().Get("Idempotency-Replayed") != "true" {
					t.Fatal("lost stable leave replay")
				}
			}
		})
	}
}

func TestPostgresCreatorProgramRevisionPreservesConfirmedReceipts(t *testing.T) {
	f := newCreatorFixture(t)
	f.publish()
	if _, _, err := f.s.EnrollCreatorRewards(f.ctx, f.creator, "receipt-enrollment", 0, true); err != nil {
		t.Fatal(err)
	}
	post := f.post()
	f.like(f.actors[1], post)
	f.like(f.actors[2], post)
	f.drain()
	before, err := f.s.CreatorRewardHistory(f.ctx, f.creator, "", 20)
	if err != nil || len(before.Items) != 1 || before.Items[0].State != "APPLIED" {
		t.Fatalf("initial receipt %+v %v", before, err)
	}
	original := before.Items[0]
	f.policy.Rules[0].ID = uuid.NewString()
	f.policy.Rules[0].Points = 15
	f.publish()
	current := readCreatorTerms(t, f)
	if current.Program == nil || current.Program.Revision != 2 {
		t.Fatal("new approved revision missing")
	}
	after, err := f.s.CreatorRewardHistory(f.ctx, f.creator, "", 20)
	if err != nil || len(after.Items) != 1 || after.Items[0].Points != original.Points || !after.Items[0].EarnedAt.Equal(original.EarnedAt) || !after.Items[0].ExpiresAt.Equal(original.ExpiresAt) {
		t.Fatal("current rules changed an original receipt", err)
	}
}
