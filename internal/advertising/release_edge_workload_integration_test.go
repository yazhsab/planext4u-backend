//go:build integration

package advertising

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/releaseworkload"
)

func TestPostgresReleaseAdPlacementEdgeWorkload(t *testing.T) {
	profile, sustained := releaseworkload.Sustained(t)
	const budget = 400 * time.Millisecond
	planned := 96
	if sustained {
		var duration time.Duration
		planned, duration = profile.Plan()
		if duration > 14*time.Minute || planned > 9950 {
			t.Fatal("advertising edge profile exceeds the signed-session or fixture admission limit")
		}
	}
	ctx, root := releaseworkload.Database(t)
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	provider := &advertisingFixtureProvider{owner: admin, t: t, body: exampleReport()}
	owner, err := NewService(admin, time.Now, Options{Provider: provider})
	if err != nil {
		t.Fatal(err)
	}
	if err = owner.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	secret := t.TempDir()
	keyPath, cachePath := filepath.Join(secret, "admission"), filepath.Join(secret, "redis")
	if err := os.WriteFile(keyPath, []byte("synthetic-edge-admission-key-32-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte(os.Getenv("P4U_RELEASE_WORKLOAD_REDIS_URL")), 0o600); err != nil {
		t.Fatal(err)
	}

	tenant, customer, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	scope := Scope{TenantID: tenant, Country: "IN", SubjectID: customer, ApplicationScope: "CUSTOMER"}
	type expectedPlacement struct {
		terms                 PlacementPolicyInput
		id, reason            string
		revision              int64
		eligible, diagnostics bool
	}
	publish := func(tenant, country, id string, terms PlacementPolicyInput) {
		t.Helper()
		raw, err := json.Marshal(terms)
		if err != nil {
			t.Fatal(err)
		}
		auth := Authorization{TenantID: tenant, Country: country, ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(),
			ApprovedBy: uuid.NewString(), Reason: "Synthetic independent advertising placement approval"}
		if err = owner.Apply(ctx, auth, PublishPlacement, id, raw); err != nil {
			t.Fatal(err)
		}
	}
	android := expectedPlacement{terms: examplePolicy(), id: uuid.NewString(), reason: "ENABLED", revision: 2, eligible: true, diagnostics: true}
	publish(tenant, "IN", android.id, android.terms)
	android.terms.ExpectedRevision = 1
	android.terms.AdUnitID = "ca-app-pub-1234567890123456/1234567802"
	publish(tenant, "IN", android.id, android.terms)
	ios := expectedPlacement{terms: examplePolicy(), id: uuid.NewString(), reason: "ENABLED", revision: 1, eligible: true, diagnostics: true}
	ios.terms.Platform = "iOS"
	ios.terms.AppID = "ca-app-pub-1234567890123456~1234567803"
	ios.terms.AdUnitID = "ca-app-pub-1234567890123456/1234567804"
	publish(tenant, "IN", ios.id, ios.terms)
	disabled := expectedPlacement{terms: examplePolicy(), id: uuid.NewString(), reason: "DISABLED", revision: 1}
	disabled.terms.Placement, disabled.terms.Enabled = "CLASSIFIEDS_BANNER", false
	publish(tenant, "IN", disabled.id, disabled.terms)
	expired := expectedPlacement{terms: examplePolicy(), id: uuid.NewString(), reason: "PROVIDER_VERIFICATION_REQUIRED", revision: 1}
	expired.terms.Placement = "CATALOG_BANNER"
	publish(tenant, "IN", expired.id, expired.terms)
	// Append a short-lived newer synthetic proof. The owner must not fall
	// back to the older, otherwise matching proof when this latest one expires.
	if _, err := admin.Exec(ctx, `
		INSERT INTO configuration.advertising_provider_proofs
			(id, policy_id, policy_revision, terms_fingerprint, proof, evidence_sha256, observed_at, expires_at)
		SELECT $1, policy_id, policy_revision, terms_fingerprint, proof, evidence_sha256,
			observed_at + interval '1 microsecond', observed_at + interval '2 microseconds'
		FROM configuration.advertising_provider_proofs WHERE policy_id=$2 AND policy_revision=1`,
		uuid.NewString(), expired.id); err != nil {
		t.Fatal(err)
	}
	foreign := expectedPlacement{terms: examplePolicy(), reason: "UNCONFIGURED"}
	foreign.terms.Placement = "SERVICE_DIRECTORY_BANNER"
	publish(uuid.NewString(), "IN", uuid.NewString(), foreign.terms)
	foreignCountry := foreign.terms
	foreignCountry.Currency = "NGN"
	publish(tenant, "NG", uuid.NewString(), foreignCountry)

	runtime, err := OpenRuntime(ctx, root.Config(), "planext4u_commerce_runtime", RuntimeConfig{
		AdmissionKeyFile: keyPath, RedisURLFile: cachePath, DiagnosticLimit: 10000,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	handler, err := NewHandler(runtime.Service, HandlerOptions{TenantID: tenant, Countries: []string{"IN", "NG"}})
	if err != nil {
		t.Fatal(err)
	}
	edge := releaseworkload.NewEdge(t, ctx, root, handler, "/v1/advertising", tenant, customer, other, planned)
	if err = runtime.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if err := root.QueryRow(ctx, `
		SELECT id::text FROM identity.sessions WHERE tenant_id=$1 AND identity_id=$2 AND country='IN' AND revoked_at IS NULL`,
		tenant, customer).Scan(&scope.SessionID); err != nil {
		t.Fatal(err)
	}
	// The test runner and container can differ slightly in wall-clock time.
	// Placement expiry is assigned by PostgreSQL, so bracket its clock once
	// rather than adding timing queries to each measured operation.
	clockBefore := time.Now()
	databaseTime, err := adNow(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	minClockOffset := databaseTime.Sub(time.Now()) - time.Second
	maxClockOffset := databaseTime.Sub(clockBefore) + time.Second
	request := func(want expectedPlacement) releaseworkload.EdgeRequest {
		return releaseworkload.EdgeRequest{Method: http.MethodGet,
			Path: "/v1/advertising/placements/" + want.terms.Placement + "?platform=" + want.terms.Platform}
	}
	read := func(ctx context.Context, want expectedPlacement) (string, error) {
		started := time.Now()
		response, err := edge.Request(ctx, request(want))
		if err != nil || response.Status != http.StatusOK || response.Header.Get("Cache-Control") != "no-store" {
			return "", fmt.Errorf("advertising placement HTTP %d %s (%v)", response.Status, response.ProblemCode(), err)
		}
		var placement Placement
		if err := json.Unmarshal(response.Body, &placement); err != nil {
			return "", err
		}
		if placement.Enabled != want.eligible || placement.Reason != want.reason || placement.PolicyID != want.id || placement.Revision != want.revision ||
			placement.Platform != want.terms.Platform || placement.Placement != want.terms.Placement ||
			placement.ApplicationScope != "CUSTOMER" || placement.Personalized || placement.DiagnosticsAllowed != want.diagnostics {
			return "", fmt.Errorf("wrong placement decision for %s/%s", want.terms.Platform, want.terms.Placement)
		}
		if !want.eligible && (placement.AppID != "" || placement.AdUnitID != "" || placement.Format != "" || placement.ValidUntil != nil) {
			return "", fmt.Errorf("denied placement exposed serving configuration")
		}
		if want.eligible {
			if placement.AppID != want.terms.AppID || placement.AdUnitID != want.terms.AdUnitID || placement.Format != want.terms.Format ||
				placement.RequiredAdvertisingConsentVersion != want.terms.AdvertisingConsentPolicyVersion {
				return "", fmt.Errorf("enabled placement lost exact current configuration")
			}
			if placement.ValidUntil == nil || !placement.ValidUntil.After(started.Add(minClockOffset)) ||
				placement.ValidUntil.After(time.Now().Add(maxClockOffset+5*time.Minute)) {
				return "", fmt.Errorf("enabled placement expiry escaped the database-clock window")
			}
		}
		if !want.diagnostics {
			if placement.AdmissionToken != "" || placement.AdmissionExpiresAt != nil {
				return "", fmt.Errorf("placement issued an unauthorized diagnostic admission")
			}
			return "", nil
		}
		receipt, err := runtime.Service.readAdmission(placement.AdmissionToken)
		if err != nil || placement.AdmissionExpiresAt == nil || !placement.AdmissionExpiresAt.Equal(*placement.ValidUntil) ||
			receipt.Tenant != scope.TenantID || receipt.Country != scope.Country || receipt.Scope != scope.ApplicationScope ||
			receipt.Subject != runtime.Service.actorHash(scope) || receipt.Session != runtime.Service.sessionHash(scope) ||
			receipt.Policy != want.id || receipt.Revision != want.revision || receipt.Platform != want.terms.Platform ||
			receipt.Placement != want.terms.Placement || receipt.AdvertisingConsent != 1 || receipt.AnalyticsConsent != 1 ||
			receipt.Expires != placement.ValidUntil.Unix() {
			return "", fmt.Errorf("diagnostic admission did not authenticate the exact placement and customer scope")
		}
		return receipt.Nonce, nil
	}
	noConsent := android
	noConsent.eligible, noConsent.diagnostics, noConsent.reason = false, false, "ADVERTISING_CONSENT_REQUIRED"
	if _, err := read(ctx, noConsent); err != nil {
		t.Fatal(err)
	}
	grant := func(purpose, version string) {
		t.Helper()
		if _, err := root.Exec(ctx, `
			INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)
			VALUES($1,$2,$3,true,$4,clock_timestamp(),1)`, uuid.NewString(), customer, purpose, version); err != nil {
			t.Fatal(err)
		}
	}
	grant("ADVERTISING", android.terms.AdvertisingConsentPolicyVersion)
	withoutAnalytics := android
	withoutAnalytics.diagnostics = false
	if _, err := read(ctx, withoutAnalytics); err != nil {
		t.Fatal(err)
	}
	grant("ANALYTICS", android.terms.AnalyticsConsentPolicyVersion)
	for _, query := range []string{"&platform=iOS", "&country=NG", "&subject_id=" + other} {
		input := request(android)
		input.Path += query
		result, err := edge.Request(ctx, input)
		if err != nil || result.Status != http.StatusUnprocessableEntity || result.ProblemCode() != "ADVERTISING_REQUEST_INVALID" {
			t.Fatalf("advertising owner accepted an untrusted query: HTTP %d (%v)", result.Status, err)
		}
	}
	edge.CheckAuthority(t, ctx, root, releaseworkload.EdgeAuthorityScenario{
		Request: request(android), PrimaryStatus: http.StatusOK, OtherStatus: http.StatusOK,
		Recover: func() {
			if _, err := read(ctx, android); err != nil {
				t.Fatal("recovered Gateway did not restore exact placement and admission:", err)
			}
		},
	})

	outcomes := []expectedPlacement{android, ios, disabled, expired, foreign}
	nonces := make([]string, planned)
	operation := func(ctx context.Context, i int) error {
		nonce, err := read(ctx, outcomes[i%len(outcomes)])
		nonces[i] = nonce
		return err
	}
	if sustained {
		releaseworkload.RunSustained(t, t.Context(), "advertising_edge_placement_http", profile, budget, operation)
	} else {
		releaseworkload.Run(t, ctx, "advertising_edge_placement_http", planned, 8, budget, operation)
	}
	seen := make(map[string]bool)
	decisions := make(map[string]int)
	for i, nonce := range nonces {
		want := outcomes[i%len(outcomes)]
		if want.diagnostics && (nonce == "" || seen[nonce]) {
			t.Fatal("enabled placement did not issue one unique diagnostic admission")
		}
		if nonce != "" {
			seen[nonce] = true
		}
		decisions[want.reason]++
	}
	proofCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var sideEffects int
	if err = root.QueryRow(proofCtx, `
		SELECT (SELECT count(*) FROM configuration.advertising_client_diagnostics WHERE tenant_id=$1)
			+ (SELECT count(*) FROM configuration.advertising_diagnostic_day_budgets b JOIN configuration.advertising_placement_policies p ON p.id=b.policy_id WHERE p.tenant_id=$1)
			+ (SELECT count(*) FROM configuration.advertising_report_batches WHERE tenant_id=$1)
			+ (SELECT count(*) FROM configuration.advertising_report_imports WHERE tenant_id=$1)
			+ (SELECT count(*) FROM configuration.advertising_cash_receipts WHERE tenant_id=$1)
			+ (SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1)`, tenant).Scan(&sideEffects); err != nil {
		t.Fatal(err)
	}
	if sideEffects != 0 || provider.reports.Load() != 0 || provider.proofs.Load() != 6 {
		t.Fatalf("placement changed finance or provider state: durable_effects=%d reports=%d proof_calls=%d", sideEffects, provider.reports.Load(), provider.proofs.Load())
	}
	edge.CheckMeasuredRequests(t, planned, map[string]any{
		"placement_decisions": decisions, "unique_diagnostic_admissions": len(seen),
		"tenant_country_and_platform_selection_verified": true, "current_revision_and_latest_proof_enforced": true,
		"advertising_and_analytics_consent_enforced": true, "client_scope_query_denied": true,
		"identity_recovery_restored_exact_placement": true, "provider_calls_during_placement": 0, "durable_side_effects": sideEffects,
	})
}
