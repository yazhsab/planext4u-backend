//go:build integration

package advertising

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/releaseworkload"
)

func TestPostgresReleaseAdTelemetryEdgeWorkload(t *testing.T) {
	const latency = 400 * time.Millisecond
	const extraImpressions = 4
	profile, sustained := releaseworkload.Sustained(t)
	planned := 48
	var duration time.Duration
	if sustained {
		planned, duration = profile.Plan()
		if duration > 14*time.Minute || planned > 4000 {
			t.Fatal("advertising telemetry edge workload exceeds its session or fixture budget")
		}
	}
	clicks, replays := (planned+4)/5, planned/10
	dailyLimit := planned + clicks + extraImpressions
	ctx, root := releaseworkload.Database(t)
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	provider := &advertisingFixtureProvider{owner: admin, t: t, body: exampleReport()}
	owner, err := NewService(admin, time.Now, Options{Provider: provider})
	if err != nil {
		t.Fatal(err)
	}
	secrets := t.TempDir()
	admissionFile, redisFile := filepath.Join(secrets, "admission"), filepath.Join(secrets, "redis")
	for path, value := range map[string]string{
		admissionFile: "synthetic-edge-telemetry-admission-key-32",
		redisFile:     os.Getenv("P4U_RELEASE_WORKLOAD_REDIS_URL"),
	} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runtime, err := OpenRuntime(ctx, root.Config(), "planext4u_commerce_runtime",
		RuntimeConfig{AdmissionKeyFile: admissionFile, RedisURLFile: redisFile, DiagnosticLimit: 10000}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	if err := runtime.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	tenant, customer := uuid.NewString(), uuid.NewString()
	handler, err := NewHandler(runtime.Service, HandlerOptions{TenantID: tenant, Countries: []string{"IN"}})
	if err != nil {
		t.Fatal(err)
	}
	requests := 2*planned + clicks + replays + 12
	edge := releaseworkload.NewEdge(t, ctx, root, handler, "/v1/advertising", tenant, customer, uuid.NewString(), requests)
	primary, secondary := uuid.NewString(), uuid.NewString()
	terms := examplePolicy()
	terms.DiagnosticDailyLimit = int64(dailyLimit)
	for _, placement := range []struct{ id, name string }{{primary, "HOME_BANNER"}, {secondary, "CATALOG_BANNER"}} {
		terms.Placement = placement.name
		raw, err := json.Marshal(terms)
		if err != nil {
			t.Fatal(err)
		}
		auth := Authorization{TenantID: tenant, Country: "IN", ChangeID: uuid.NewString(),
			RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Synthetic telemetry edge workload"}
		if err := owner.Apply(ctx, auth, PublishPlacement, placement.id, raw); err != nil {
			t.Fatal(err)
		}
	}
	for purpose, version := range map[string]string{
		"ADVERTISING": terms.AdvertisingConsentPolicyVersion, "ANALYTICS": terms.AnalyticsConsentPolicyVersion,
	} {
		if _, err := root.Exec(ctx, `
			INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)
			VALUES($1,$2,$3,true,$4,clock_timestamp(),1)`, uuid.NewString(), customer, purpose, version); err != nil {
			t.Fatal(err)
		}
	}
	now, err := adNow(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	day := now.Format(time.DateOnly)
	if now.Add(duration+time.Minute).Format(time.DateOnly) != day {
		t.Fatal("advertising telemetry workload must finish within one UTC budget day")
	}
	admit := func(ctx context.Context, name, id string) (string, error) {
		response, err := edge.Request(ctx, releaseworkload.EdgeRequest{Method: http.MethodGet,
			Path: "/v1/advertising/placements/" + name + "?platform=Android"})
		if err != nil || response.Status != http.StatusOK {
			return "", fmt.Errorf("placement HTTP %d %s (%v)", response.Status, response.ProblemCode(), err)
		}
		var placement Placement
		if json.Unmarshal(response.Body, &placement) != nil || !placement.Enabled || !placement.DiagnosticsAllowed ||
			placement.PolicyID != id || placement.AdmissionToken == "" {
			return "", fmt.Errorf("placement %s did not issue scoped telemetry admission", name)
		}
		return placement.AdmissionToken, nil
	}
	diagnostic := func(token, kind string) releaseworkload.EdgeRequest {
		body, _ := json.Marshal(DiagnosticInput{AdmissionToken: token, EventKind: kind})
		return releaseworkload.EdgeRequest{Method: http.MethodPost, Path: "/v1/advertising/diagnostics", Body: body}
	}
	record := func(ctx context.Context, input releaseworkload.EdgeRequest, replay bool) error {
		response, err := edge.Request(ctx, input)
		if err != nil || response.Status != http.StatusOK || response.Header.Get("Cache-Control") != "no-store" {
			return fmt.Errorf("diagnostic HTTP %d %s (%v)", response.Status, response.ProblemCode(), err)
		}
		var receipt DiagnosticReceipt
		if json.Unmarshal(response.Body, &receipt) != nil || !receipt.Recorded || receipt.Replay != replay ||
			receipt.Basis != "UNVERIFIED_SDK_DIAGNOSTIC" || receipt.ObservedDay != day {
			return fmt.Errorf("diagnostic receipt did not match replay and budget day")
		}
		return nil
	}
	admittedImpression := func(name, id string) releaseworkload.EdgeRequest {
		t.Helper()
		token, err := admit(ctx, name, id)
		if err != nil {
			t.Fatal(err)
		}
		return diagnostic(token, "IMPRESSION")
	}
	first := admittedImpression("HOME_BANNER", primary)
	independent := admittedImpression("CATALOG_BANNER", secondary)
	checkIndependentDiagnosticPolicies(t, ctx, root, primary, day, func(ctx context.Context) error {
		return record(ctx, first, false)
	}, func(ctx context.Context) error {
		return record(ctx, independent, false)
	})

	authorityInput := admittedImpression("HOME_BANNER", primary)
	faultInput := admittedImpression("HOME_BANNER", primary)
	edge.CheckAuthority(t, ctx, root, releaseworkload.EdgeAuthorityScenario{
		Request: authorityInput, FaultRequest: faultInput, PrimaryStatus: http.StatusOK,
		OtherStatus: http.StatusForbidden, OtherCode: "ADVERTISING_SCOPE_REQUIRED",
		Recover: func() {
			if err := record(ctx, faultInput, false); err != nil {
				t.Fatal("the original admission did not recover without a partial write:", err)
			}
		},
	})
	operation := func(ctx context.Context, i int) error {
		token, err := admit(ctx, "HOME_BANNER", primary)
		if err != nil {
			return err
		}
		input := diagnostic(token, "IMPRESSION")
		if err := record(ctx, input, false); err != nil {
			return err
		}
		if i%5 == 0 {
			if err := record(ctx, diagnostic(token, "CLICK"), false); err != nil {
				return err
			}
		}
		if (i+1)%10 == 0 {
			return record(ctx, input, true)
		}
		return nil
	}
	if sustained {
		releaseworkload.RunSustained(t, t.Context(), "advertising_edge_telemetry_http", profile, latency, operation)
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
	} else {
		releaseworkload.Run(t, ctx, "advertising_edge_telemetry_http", planned, 8, latency, operation)
	}
	last := admittedImpression("HOME_BANNER", primary)
	var fresh atomic.Int64
	releaseworkload.Run(t, ctx, "advertising_edge_telemetry_duplicate_http", 8, 8, latency, func(ctx context.Context, _ int) error {
		response, err := edge.Request(ctx, last)
		if err != nil || response.Status != http.StatusOK {
			return fmt.Errorf("duplicate was not accepted as a write or a replay: HTTP %d (%v)", response.Status, err)
		}
		var receipt DiagnosticReceipt
		if json.Unmarshal(response.Body, &receipt) != nil || !receipt.Recorded || receipt.ObservedDay != day ||
			receipt.Basis != "UNVERIFIED_SDK_DIAGNOSTIC" {
			return fmt.Errorf("duplicate diagnostic response lost its receipt")
		}
		if !receipt.Replay {
			fresh.Add(1)
		}
		return nil
	})
	if fresh.Load() != 1 {
		t.Fatalf("concurrent admission created %d fresh events, want 1", fresh.Load())
	}
	var used int
	if err := root.QueryRow(ctx, `
		SELECT used FROM configuration.advertising_diagnostic_day_budgets
		WHERE policy_id=$1 AND observed_day=$2`, primary, day).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if used != dailyLimit {
		t.Fatalf("daily cap test requires a full fixture budget: used %d of %d", used, dailyLimit)
	}
	overCap, err := edge.Request(ctx, admittedImpression("HOME_BANNER", primary))
	if err != nil || overCap.Status != http.StatusTooManyRequests || overCap.ProblemCode() != "ADVERTISING_RATE_LIMITED" {
		t.Fatalf("fresh event passed the daily cap: HTTP %d %s (%v)", overCap.Status, overCap.ProblemCode(), err)
	}
	if err := record(ctx, last, true); err != nil {
		t.Fatal("exact replay failed at the daily cap:", err)
	}
	var impressions, storedClicks, independentEvents, total, budget, financialRows int
	if err := root.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE policy_id=$1 AND event_kind='IMPRESSION' AND observed_day=$4),
		       count(*) FILTER (WHERE policy_id=$1 AND event_kind='CLICK' AND observed_day=$4),
		       count(*) FILTER (WHERE policy_id=$2 AND event_kind='IMPRESSION' AND observed_day=$4),
		       count(*),
		       (SELECT COALESCE(sum(used),0) FROM configuration.advertising_diagnostic_day_budgets WHERE policy_id IN ($1,$2)),
		       (SELECT count(*) FROM configuration.advertising_report_batches WHERE tenant_id=$3)
		       +(SELECT count(*) FROM configuration.advertising_report_imports WHERE tenant_id=$3)
		       +(SELECT count(*) FROM configuration.advertising_cash_receipts WHERE tenant_id=$3)
		       +(SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$3)
		FROM configuration.advertising_client_diagnostics WHERE tenant_id=$3`,
		primary, secondary, tenant, day).Scan(&impressions, &storedClicks, &independentEvents, &total, &budget, &financialRows); err != nil {
		t.Fatal(err)
	}
	if impressions != planned+extraImpressions || storedClicks != clicks || independentEvents != 1 ||
		total != dailyLimit+1 || budget != total || financialRows != 0 || provider.reports.Load() != 0 || provider.proofs.Load() != 2 {
		t.Fatalf("telemetry did not reconcile: impressions=%d clicks=%d independent=%d rows=%d budget=%d financial=%d provider_reports=%d proofs=%d",
			impressions, storedClicks, independentEvents, total, budget, financialRows, provider.reports.Load(), provider.proofs.Load())
	}
	edge.CheckMeasuredRequests(t, requests, map[string]any{
		"stored_impressions": impressions + independentEvents, "stored_clicks": storedClicks,
		"unique_diagnostics": total, "consumed_daily_budget": budget, "financial_rows_created": financialRows,
		"provider_report_calls": provider.reports.Load(), "cross_customer_admission_denied": true,
		"independent_placement_progress_under_lock": true, "one_record_for_eight_concurrent_retries": true,
		"fresh_write_rejected_at_cap_and_exact_replay_accepted": true,
	})
}

func checkIndependentDiagnosticPolicies(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	policyID, day string, blocked, independent func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	hold, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(t.Context())
	if err := lockDiagnosticDay(ctx, hold, policyID, day); err != nil {
		t.Fatal(err)
	}
	var holderPID int
	if err := hold.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- blocked(ctx) }()
	for {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND $1=ANY(pg_blocking_pids(pid)))`,
			holderPID).Scan(&waiting)
		if err != nil {
			t.Fatal("could not confirm specific placement wait:", err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("write bypassed its placement budget lock: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	otherCtx, releaseOther := context.WithTimeout(ctx, 2*time.Second)
	defer releaseOther()
	if err := independent(otherCtx); err != nil {
		t.Fatal("unrelated placement was held behind another budget:", err)
	}
	if err := hold.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal("waiting placement did not resume:", err)
	}
}
