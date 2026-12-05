//go:build integration

package advertising

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/releaseworkload"
)

func TestPostgresReleaseAdTelemetryWorkload(t *testing.T) {
	profile, sustained := releaseworkload.Sustained(t)
	ctx, root := releaseworkload.Database(t)
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_runtime")
	provider := &advertisingFixtureProvider{owner: admin, t: t, body: exampleReport()}
	owner, err := NewService(admin, time.Now, Options{Provider: provider})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(runtime, time.Now, Options{
		AdmissionKey:      []byte("synthetic-load-admission-key-32-bytes"),
		DiagnosticLimiter: gateway.UnlimitedLimiter{},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, svc := range []*Service{owner, service} {
		if err = svc.Ready(ctx); err != nil {
			t.Fatal(err)
		}
	}
	scope := releaseworkload.Scope{
		Tenant: uuid.NewString(), Country: "IN", Subject: uuid.NewString(), Session: uuid.NewString(), Roles: "CUSTOMER",
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,clock_timestamp())`, scope.Subject, scope.Tenant)
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'CUSTOMER',clock_timestamp())`, scope.Subject)
	exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,authenticated_at,last_seen_at,refresh_expires_at)
	VALUES($1,$2,$3,'IN','synthetic-load','synthetic-load',clock_timestamp(),clock_timestamp(),clock_timestamp()+interval '1 day')`, scope.Session, scope.Subject, scope.Tenant)
	for _, purpose := range []string{"ADVERTISING", "ANALYTICS"} {
		exec(`INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)
		VALUES($1,$2,$3,true,$4,clock_timestamp(),1)`, uuid.NewString(), scope.Subject, purpose, strings.ToLower(purpose)+"-v1")
	}

	events := 48
	var phaseBudget time.Duration
	if sustained {
		events, phaseBudget = profile.Plan()
	}
	policy := examplePolicy()
	policy.DiagnosticDailyLimit = int64(events + 1)
	id := uuid.NewString()
	raw, _ := json.Marshal(policy)
	auth := Authorization{TenantID: scope.Tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Synthetic telemetry workload with independently reviewed fixture policy"}
	if err = owner.Apply(ctx, auth, PublishPlacement, id, raw); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(service, HandlerOptions{TenantID: scope.Tenant, Countries: []string{"IN"}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	admit := func(ctx context.Context) (string, error) {
		var placement Placement
		status, err := releaseworkload.Request(ctx, server, http.MethodGet, "/v1/advertising/placements/HOME_BANNER?platform=Android", scope, nil, &placement)
		if err != nil || status != http.StatusOK || !placement.Enabled || placement.AdmissionToken == "" {
			return "", fmt.Errorf("advertising admission HTTP %d, %v", status, err)
		}
		return placement.AdmissionToken, nil
	}
	observe := func(ctx context.Context, token string) (DiagnosticReceipt, int, error) {
		var receipt DiagnosticReceipt
		input, err := json.Marshal(DiagnosticInput{AdmissionToken: token, EventKind: "IMPRESSION"})
		if err != nil {
			return receipt, 0, err
		}
		status, err := releaseworkload.Request(ctx, server, http.MethodPost, "/v1/advertising/diagnostics", scope, input, &receipt)
		if err != nil {
			return receipt, status, err
		}
		if status == http.StatusOK && (!receipt.Recorded || receipt.Basis != "UNVERIFIED_SDK_DIAGNOSTIC") {
			return receipt, status, fmt.Errorf("unexpected advertising diagnostic receipt")
		}
		return receipt, status, nil
	}
	if sustained {
		const finalChecks = 15 * time.Second
		now, err := adNow(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		if now.Add(phaseBudget+finalChecks).Format(time.DateOnly) != now.Format(time.DateOnly) {
			t.Fatal("sustained advertising workload must fit before UTC midnight to verify one exact daily budget")
		}
		day := now.Format(time.DateOnly)
		var fresh, replays atomic.Int64
		releaseworkload.RunSustained(t, t.Context(), "ad_impression_http", profile, 400*time.Millisecond, func(ctx context.Context, _ int) error {
			token, err := admit(ctx)
			if err != nil {
				return err
			}
			receipt, status, err := observe(ctx, token)
			if err != nil || status != http.StatusOK || receipt.Replay || receipt.ObservedDay != day {
				return fmt.Errorf("fresh impression HTTP %d, replay=%v, day=%q, %v", status, receipt.Replay, receipt.ObservedDay, err)
			}
			if fresh.Add(1)%10 == 0 {
				receipt, status, err = observe(ctx, token)
				if err != nil || status != http.StatusOK || !receipt.Replay || receipt.ObservedDay != day {
					return fmt.Errorf("impression replay HTTP %d, replay=%v, day=%q, %v", status, receipt.Replay, receipt.ObservedDay, err)
				}
				replays.Add(1)
			}
			return nil
		})
		if fresh.Load() != int64(events) || replays.Load() != int64(events/10) {
			t.Fatalf("sustained impression counts: fresh=%d want %d, replays=%d want %d", fresh.Load(), events, replays.Load(), events/10)
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(t.Context(), finalChecks)
		defer cancel()
	} else {
		// The smoke keeps the request and ingest measurements separate.
		admissions := make([]string, events)
		releaseworkload.Run(t, ctx, "ad_admission_http", events, 8, 400*time.Millisecond, func(ctx context.Context, i int) error {
			token, err := admit(ctx)
			admissions[i] = token
			return err
		})
		releaseworkload.Run(t, ctx, "ad_diagnostic_http", events, 8, 400*time.Millisecond, func(ctx context.Context, i int) error {
			receipt, status, err := observe(ctx, admissions[i])
			if err != nil || status != http.StatusOK || receipt.Replay {
				return fmt.Errorf("new diagnostic HTTP %d, replay=%v, %v", status, receipt.Replay, err)
			}
			return nil
		})
	}
	last, err := admit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var written atomic.Int64
	releaseworkload.Run(t, ctx, "ad_concurrent_duplicate_http", 8, 8, 400*time.Millisecond, func(ctx context.Context, _ int) error {
		receipt, status, err := observe(ctx, last)
		if err != nil || status != http.StatusOK {
			return fmt.Errorf("duplicate diagnostic HTTP %d, %v", status, err)
		}
		if !receipt.Replay {
			written.Add(1)
		}
		return nil
	})
	if written.Load() != 1 {
		t.Fatal("concurrent identical event was not recorded exactly once", written.Load())
	}
	excess, err := admit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, status, err := observe(ctx, excess); err != nil || status != http.StatusTooManyRequests {
		t.Fatalf("fresh admission bypassed the daily budget: HTTP %d, %v", status, err)
	}
	if replay, status, err := observe(ctx, last); err != nil || status != http.StatusOK || !replay.Replay {
		t.Fatalf("accepted impression did not replay at the cap: HTTP %d, replay=%v, %v", status, replay.Replay, err)
	}
	var stored, impressions, days, used, imports int
	if err = root.QueryRow(ctx, `SELECT
		count(*), count(*) FILTER (WHERE event_kind='IMPRESSION'), count(DISTINCT observed_day),
		(SELECT COALESCE(sum(used),0) FROM configuration.advertising_diagnostic_day_budgets WHERE policy_id=$1),
		(SELECT count(*) FROM configuration.advertising_report_batches WHERE tenant_id=$2) +
		(SELECT count(*) FROM configuration.advertising_report_imports WHERE tenant_id=$2)
		FROM configuration.advertising_client_diagnostics WHERE policy_id=$1`, id, scope.Tenant).Scan(&stored, &impressions, &days, &used, &imports); err != nil {
		t.Fatal(err)
	}
	if stored != events+1 || impressions != stored || days != 1 || used != stored || imports != 0 || provider.reports.Load() != 0 {
		t.Fatalf("unexpected diagnostic accounting: stored=%d impressions=%d days=%d used=%d imports=%d provider_calls=%d",
			stored, impressions, days, used, imports, provider.reports.Load())
	}
}
