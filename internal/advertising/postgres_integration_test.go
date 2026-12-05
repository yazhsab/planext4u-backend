//go:build integration

package advertising

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type advertisingFixtureProvider struct {
	verifyHook func()
	fail       atomic.Bool
	spoof      atomic.Bool
	reports    atomic.Int64
	proofs     atomic.Int64
	mu         sync.Mutex
	body       []byte
	owner      *pgxpool.Pool
	t          *testing.T
}

func (p *advertisingFixtureProvider) check() {
	if p.owner.Stat().AcquiredConns() != 0 {
		p.t.Error("provider I/O retained an owning database connection")
	}
}
func (p *advertisingFixtureProvider) VerifyPlacement(_ context.Context, v PlacementPolicyInput) (PlacementVerification, error) {
	p.check()
	p.proofs.Add(1)
	p.mu.Lock()
	hook := p.verifyHook
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	if p.fail.Load() {
		return PlacementVerification{}, ErrProviderUnavailable
	}
	return PlacementVerification{PublisherID: v.PublisherID, AppID: v.AppID, AdUnitID: v.AdUnitID, Platform: v.Platform, Format: v.Format, Currency: v.Currency, ReportingTimeZone: v.ReportingTimeZone, EvidenceSHA256: digest(v)}, nil
}
func (p *advertisingFixtureProvider) Report(_ context.Context, r ReportRequest) (ProviderReport, error) {
	p.check()
	p.reports.Add(1)
	if p.fail.Load() {
		return ProviderReport{}, ErrProviderUnavailable
	}
	p.mu.Lock()
	b := append([]byte(nil), p.body...)
	p.mu.Unlock()
	if p.spoof.Load() {
		return ProviderReport{EvidenceBody: b, EstimatedEarningsMicros: "999999999999999999999", RecognizedRevenue: true, Complete: true}, nil
	}
	return ParseNetworkReport(b, r, "America/Los_Angeles")
}
func TestPostgresAdvertisingGovernanceAnonymousDiagnosticsReportsAndRecovery(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_DATABASE_TEST_URL")
	restricted := func(role string) *pgxpool.Pool {
		cfg := integrationfixture.RuntimePool(t, ctx, root, role).Config()
		cfg.MaxConns = 1
		p, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	adminPool, publicPool := restricted("planext4u_admin_runtime"), restricted("planext4u_commerce_runtime")
	provider := &advertisingFixtureProvider{owner: adminPool, t: t, body: exampleReport()}
	options := Options{Provider: provider, AdmissionKey: []byte("synthetic-admission-signing-key-32-bytes"), DiagnosticLimiter: gateway.UnlimitedLimiter{}}
	owner, e := NewService(adminPool, time.Now, options)
	if e != nil {
		t.Fatal(e)
	}
	public, e := NewService(publicPool, time.Now, options)
	if e != nil {
		t.Fatal(e)
	}
	if e = owner.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	if e = public.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", ApplicationScope: "CUSTOMER", SubjectID: uuid.NewString(), SessionID: uuid.NewString()}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := root.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	waitForProofExpiry := func(t *testing.T, policy string) {
		t.Helper()
		var deadline, observed time.Time
		if err := root.QueryRow(ctx, `SELECT expires_at FROM configuration.advertising_provider_proofs WHERE policy_id=$1 ORDER BY observed_at DESC,id DESC LIMIT 1`, policy).Scan(&deadline); err != nil {
			t.Fatal(err)
		}
		if _, err := root.Exec(ctx, `SELECT pg_sleep(GREATEST(0,EXTRACT(EPOCH FROM ($1::timestamptz-clock_timestamp())))+0.025)`, deadline); err != nil {
			t.Fatal(err)
		}
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&observed); err != nil || observed.Before(deadline) {
			t.Fatal("database proof expiry was not observed", observed, deadline, err)
		}
	}
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'fixture',$1,clock_timestamp())`, scope.SubjectID, scope.TenantID)
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at)VALUES($1,'CUSTOMER',clock_timestamp())`, scope.SubjectID)
	exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,authenticated_at,last_seen_at,refresh_expires_at)VALUES($1,$2,$3,$4,'synthetic-ads-device','synthetic-ads-device-hash',clock_timestamp(),clock_timestamp(),clock_timestamp()+interval '1 day')`, scope.SessionID, scope.SubjectID, scope.TenantID, scope.Country)
	consent := func(purpose, version string, granted bool) {
		t.Helper()
		exec(`INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)SELECT $1,$2,$3,$4,$5,clock_timestamp(),COALESCE(max(version),0)+1 FROM identity.consent_evidence WHERE identity_id=$2 AND purpose=$3`, uuid.NewString(), scope.SubjectID, purpose, granted, version)
	}
	auth := Authorization{TenantID: scope.TenantID, Country: scope.Country, RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Synthetic independent advertising policy acceptance", ChangeID: uuid.NewString()}
	policyID := uuid.NewString()
	terms := examplePolicy()
	terms.DiagnosticDailyLimit = 3
	publish := func(a Authorization, id string, p PlacementPolicyInput) error {
		raw, _ := json.Marshal(p)
		return owner.Apply(ctx, a, PublishPlacement, id, raw)
	}
	t.Run("default-off-governance-exact-replay-and-scope", func(t *testing.T) {
		value, e := public.Placement(ctx, scope, "Android", "HOME_BANNER")
		if e != nil || value.Enabled || value.AppID != "" || value.AdmissionToken != "" || value.Reason != "UNCONFIGURED" {
			t.Fatal(value, e)
		}
		bad := auth
		bad.ApprovedBy = bad.RequestedBy
		if e = publish(bad, policyID, terms); !errors.Is(e, ErrForbidden) {
			t.Fatal("self approval accepted", e)
		}
		provider.fail.Store(true)
		if e = publish(auth, policyID, terms); !errors.Is(e, ErrProviderUnavailable) {
			t.Fatal("unverified IDs published", e)
		}
		var count int
		if e = root.QueryRow(ctx, `SELECT count(*) FROM configuration.advertising_policy_versions WHERE policy_id=$1`, policyID).Scan(&count); e != nil || count != 0 {
			t.Fatal("provider outage created policy", count, e)
		}
		provider.fail.Store(false)
		if e = publish(auth, policyID, terms); e != nil {
			t.Fatal(e)
		}
		calls := provider.proofs.Load()
		provider.fail.Store(true)
		if e = publish(auth, policyID, terms); e != nil || provider.proofs.Load() != calls {
			t.Fatal("lost policy ACK replay needed provider", e)
		}
		provider.fail.Store(false)
		changed := terms
		changed.DiagnosticDailyLimit++
		if e = publish(auth, policyID, changed); !errors.Is(e, ErrConflict) {
			t.Fatal("same command changed policy", e)
		}
		stale := auth
		stale.ChangeID = uuid.NewString()
		if e = publish(stale, policyID, terms); !errors.Is(e, ErrConflict) {
			t.Fatal("stale revision accepted", e)
		}
		foreign := scope
		foreign.TenantID = uuid.NewString()
		if v, e := public.Placement(ctx, foreign, "Android", "HOME_BANNER"); !errors.Is(e, ErrForbidden) || v.Enabled {
			t.Fatal(v, e)
		}
		foreign = scope
		foreign.Country = "NG"
		if v, e := public.Placement(ctx, foreign, "Android", "HOME_BANNER"); !errors.Is(e, ErrForbidden) || v.Enabled {
			t.Fatal(v, e)
		}
		foreign = scope
		foreign.ApplicationScope = "VENDOR"
		if _, e := public.Placement(ctx, foreign, "Android", "HOME_BANNER"); !errors.Is(e, ErrInvalid) {
			t.Fatal("untrusted application scope accepted", e)
		}
	})
	var admissionValue Placement
	t.Run("advertising-and-analytics-opt-in-are-independent", func(t *testing.T) {
		value, e := public.Placement(ctx, scope, "Android", "HOME_BANNER")
		if e != nil || value.Enabled || value.Reason != "ADVERTISING_CONSENT_REQUIRED" {
			t.Fatal(value, e)
		}
		consent("ANALYTICS", "analytics-v1", true)
		value, e = public.Placement(ctx, scope, "Android", "HOME_BANNER")
		if e != nil || value.Enabled {
			t.Fatal("analytics was mistaken for advertising consent", value, e)
		}
		consent("ADVERTISING", "advertising-v1", true)
		consent("ANALYTICS", "analytics-v1", false)
		value, e = public.Placement(ctx, scope, "Android", "HOME_BANNER")
		if e != nil || !value.Enabled || value.DiagnosticsAllowed || value.AdmissionToken != "" || value.Personalized {
			t.Fatal("analytics opt-out was ignored", value, e)
		}
		consent("ANALYTICS", "analytics-v1", true)
		admissionValue, e = public.Placement(ctx, scope, "Android", "HOME_BANNER")
		if e != nil || !admissionValue.Enabled || !admissionValue.DiagnosticsAllowed || admissionValue.AdmissionToken == "" {
			t.Fatal(admissionValue, e)
		}
		token, _ := base64.RawURLEncoding.DecodeString(strings.Split(admissionValue.AdmissionToken, ".")[0])
		if strings.Contains(string(token), scope.SubjectID) {
			t.Fatal("raw subject retained in admission")
		}
	})
	t.Run("concurrent-dedup-cumulative-day-cap-revocation-and-restart", func(t *testing.T) {
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		replays := make(chan bool, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, e := public.RecordDiagnostic(ctx, scope, DiagnosticInput{admissionValue.AdmissionToken, "IMPRESSION"})
				errs <- e
				replays <- r.Replay
			}()
		}
		wg.Wait()
		close(errs)
		close(replays)
		for e := range errs {
			if e != nil {
				t.Fatal(e)
			}
		}
		n := 0
		for r := range replays {
			if r {
				n++
			}
		}
		if n != 7 {
			t.Fatal("SDK callback duplicated", n)
		}
		for _, kind := range []string{"REQUESTED", "LOADED"} {
			if _, e = public.RecordDiagnostic(ctx, scope, DiagnosticInput{admissionValue.AdmissionToken, kind}); e != nil {
				t.Fatal(e)
			}
		}
		if _, e = public.RecordDiagnostic(ctx, scope, DiagnosticInput{admissionValue.AdmissionToken, "CLICK"}); !errors.Is(e, ErrRateLimited) {
			t.Fatal("daily bound bypassed", e)
		}
		terms.ExpectedRevision = 1
		auth.ChangeID = uuid.NewString()
		if e = publish(auth, policyID, terms); e != nil {
			t.Fatal(e)
		}
		if _, e = public.RecordDiagnostic(ctx, scope, DiagnosticInput{admissionValue.AdmissionToken, "CLICK"}); !errors.Is(e, ErrConflict) {
			t.Fatal("old policy token accepted", e)
		}
		fresh, e := public.Placement(ctx, scope, "Android", "HOME_BANNER")
		if e != nil {
			t.Fatal(e)
		}
		if _, e = public.RecordDiagnostic(ctx, scope, DiagnosticInput{fresh.AdmissionToken, "CLICK"}); !errors.Is(e, ErrRateLimited) {
			t.Fatal("policy revision reset same-day bound", e)
		}
		consent("ANALYTICS", "analytics-v1", false)
		if _, e = public.RecordDiagnostic(ctx, scope, DiagnosticInput{fresh.AdmissionToken, "CLICK"}); !errors.Is(e, ErrForbidden) {
			t.Fatal("revoked consent accepted", e)
		}
		consent("ANALYTICS", "analytics-v1", true)
		restarted, _ := NewService(publicPool, time.Now, options)
		value, e := restarted.Placement(ctx, scope, "Android", "HOME_BANNER")
		if e != nil || !value.Enabled {
			t.Fatal(value, e)
		}
		wrong := scope
		wrong.SubjectID = uuid.NewString()
		if _, e = restarted.RecordDiagnostic(ctx, wrong, DiagnosticInput{value.AdmissionToken, "CLICK"}); !errors.Is(e, ErrForbidden) {
			t.Fatal("admission crossed actor", e)
		}
		expired, _ := restarted.readAdmission(value.AdmissionToken)
		expired.Issued -= 600
		expired.Expires -= 600
		if _, e = restarted.RecordDiagnostic(ctx, scope, DiagnosticInput{restarted.sign(expired), "CLICK"}); !errors.Is(e, ErrForbidden) {
			t.Fatal("expired admission accepted", e)
		}
		if _, e = publicPool.Exec(ctx, `SELECT requested_by,approved_by FROM configuration.advertising_policy_versions LIMIT 1`); e == nil {
			t.Fatal("SDK runtime received private approval identities")
		}
		_, e = publicPool.Exec(ctx, `SELECT * FROM identity.sessions LIMIT 1`)
		if e == nil {
			t.Fatal("anonymous diagnostics received raw session authority")
		}
		rows, e := root.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema='configuration'AND table_name='advertising_client_diagnostics'`)
		if e != nil {
			t.Fatal(e)
		}
		for rows.Next() {
			var name string
			rows.Scan(&name)
			for _, forbidden := range []string{"subject", "device", "session", "actor", "response", "amount", "client_time"} {
				if strings.Contains(name, forbidden) {
					t.Error("private/client-money diagnostic column", name)
				}
			}
		}
		rows.Close()
	})
	t.Run("provider-report-evidence-corrections-and-receipt-before-outage", func(t *testing.T) {
		a := ImportAuthorization{TenantID: scope.TenantID, Country: scope.Country, CommandID: uuid.NewString(), RequestedBy: auth.RequestedBy}
		input := ImportInput{PolicyID: policyID, ExpectedRevision: 2, StartDate: "2026-10-01", EndDate: "2026-10-02"}
		provider.spoof.Store(true)
		original, replay, e := owner.ImportReport(ctx, a, input)
		provider.spoof.Store(false)
		if e != nil || replay || original.EstimatedEarningsMicros != "99999000000" || original.RecognizedRevenue || !original.Complete {
			t.Fatal(original, replay, e)
		}
		wantPerformance := ReportPerformance{ImpressionCTRBasisPoints: "200", EstimatedECPMMicros: "199994000"}
		if original.Performance == nil || *original.Performance != wantPerformance {
			t.Fatal("import did not return report-derived performance", original.Performance)
		}
		restarted, _ := NewService(adminPool, time.Now, Options{})
		again, replay, e := restarted.ImportReport(ctx, a, input)
		if e != nil || !replay || again.ID != original.ID || again.Performance == nil || *again.Performance != wantPerformance {
			t.Fatal("lost import ACK required provider", again, replay, e)
		}
		wrong := input
		wrong.EndDate = "2026-10-03"
		if _, _, e = owner.ImportReport(ctx, a, wrong); !errors.Is(e, ErrConflict) {
			t.Fatal("same import changed period", e)
		}
		provider.mu.Lock()
		provider.body = []byte(strings.Replace(string(exampleReport()), `"microsValue":"100000000000"`, `"microsValue":"90000000000"`, 1))
		provider.mu.Unlock()
		a.CommandID = uuid.NewString()
		corrected, _, e := owner.ImportReport(ctx, a, input)
		if e != nil || corrected.ID == original.ID || corrected.SupersedesBatchID != original.ID || corrected.EstimatedEarningsMicros != "89999000000" ||
			corrected.Performance == nil || corrected.Performance.EstimatedECPMMicros != "179994400" {
			t.Fatal(corrected, e)
		}
		provider.mu.Lock()
		provider.body = exampleReport()
		provider.mu.Unlock()
		a.CommandID = uuid.NewString()
		restored, wasReplay, e := owner.ImportReport(ctx, a, input)
		if e != nil || wasReplay || restored.ID == original.ID || restored.SupersedesBatchID != corrected.ID || restored.EstimatedEarningsMicros != original.EstimatedEarningsMicros {
			t.Fatal("A to B to A provider observation was deduplicated into stale history", restored, wasReplay, e)
		}
		currentWorkspace, e := owner.Workspace(ctx, scope)
		if e != nil || len(currentWorkspace.Reports) < 3 || currentWorkspace.Reports[0].ID != restored.ID ||
			currentWorkspace.Reports[0].Performance == nil || *currentWorkspace.Reports[0].Performance != wantPerformance ||
			currentWorkspace.Reports[1].Performance == nil || *currentWorkspace.Reports[1].Performance != *corrected.Performance {
			t.Fatal("latest corrected report remained B", currentWorkspace, e)
		}
		restoredReplay, replayed, e := restarted.ImportReport(ctx, a, input)
		if e != nil || !replayed || restoredReplay.ID != restored.ID {
			t.Fatal("A2 lost ACK changed original observation", restoredReplay, replayed, e)
		}
		var preserved bool
		if e = root.QueryRow(ctx, `SELECT evidence_sha256=encode(sha256(evidence_body),'hex') AND NOT(snapshot ? 'performance')
			FROM configuration.advertising_report_batches WHERE id=$1`, original.ID).Scan(&preserved); e != nil || !preserved {
			t.Fatal("original provider evidence lost", e)
		}
		if _, e = adminPool.Exec(ctx, `UPDATE configuration.advertising_report_batches SET complete=false WHERE id=$1`, original.ID); e == nil {
			t.Fatal("report evidence mutable")
		}
		provider.fail.Store(true)
		a.CommandID = uuid.NewString()
		if _, _, e = owner.ImportReport(ctx, a, input); !errors.Is(e, ErrProviderUnavailable) {
			t.Fatal("provider outage became zero", e)
		}
		workspace, e := owner.Workspace(ctx, scope)
		if e != nil || workspace.ReportState != "IMPORT_FAILED" || len(workspace.Reports) != 3 || workspace.RecognizedRevenue {
			t.Fatal(workspace, e)
		}
		provider.fail.Store(false)
		exec(`UPDATE configuration.advertising_report_imports SET next_attempt_at=clock_timestamp() WHERE command_id=$1`, a.CommandID)
		if n, e := owner.RecoverImports(ctx, 10); e != nil || n != 1 {
			t.Fatal("failed import restart recovery", n, e)
		}
		provider.mu.Lock()
		provider.body = []byte(strings.Replace(string(exampleReport()), `"matchingRowCount":"2"`, `"matchingRowCount":"3","warnings":[{"type":"DATA_DELAYED","description":"upstream detail"}]`, 1))
		provider.mu.Unlock()
		a.CommandID = uuid.NewString()
		warning, _, e := owner.ImportReport(ctx, a, input)
		if e != nil || warning.Complete || len(warning.WarningTypes) != 2 {
			t.Fatal(warning, e)
		}
		foreign := a
		foreign.Country = "NG"
		foreign.CommandID = uuid.NewString()
		if _, _, e = owner.ImportReport(ctx, foreign, input); !errors.Is(e, ErrNotFound) {
			t.Fatal("cross-country policy report imported", e)
		}
		if _, e = publicPool.Exec(ctx, `SELECT * FROM configuration.advertising_report_batches`); e == nil {
			t.Fatal("SDK role received provider report evidence")
		}
	})
	t.Run("exact-policy-proof-refresh-expiry-outage-and-urgent-disable", func(t *testing.T) {
		short := examplePolicy()
		short.Placement = "CATALOG_BANNER"
		id := uuid.NewString()
		a := auth
		a.ChangeID = uuid.NewString()
		owner.proofLifetime = 2 * time.Second
		if e = publish(a, id, short); e != nil {
			t.Fatal(e)
		}
		before, e := public.Placement(ctx, scope, "Android", short.Placement)
		if e != nil || !before.Enabled {
			t.Fatal(before, e)
		}
		if before.AdmissionToken == "" || before.AdmissionExpiresAt == nil || before.ValidUntil == nil || !before.AdmissionExpiresAt.Equal(*before.ValidUntil) {
			t.Fatal("short proof did not issue a bounded token", before)
		}
		shortClaim, readErr := public.readAdmission(before.AdmissionToken)
		if readErr != nil || shortClaim.Expires-shortClaim.Issued > 2 {
			t.Fatal("short proof token was rejected or expanded", shortClaim, readErr)
		}
		if _, e = public.RecordDiagnostic(ctx, scope, DiagnosticInput{before.AdmissionToken, "IMPRESSION"}); e != nil {
			t.Fatal("legitimate short-proof token could not record", e)
		}
		waitForProofExpiry(t, id)
		if _, e = public.RecordDiagnostic(ctx, scope, DiagnosticInput{before.AdmissionToken, "CLICK"}); !errors.Is(e, ErrForbidden) {
			t.Fatal("expired short-proof token recorded", e)
		}
		expired, e := public.Placement(ctx, scope, "Android", short.Placement)
		if e != nil || expired.Enabled || expired.Reason != "PROVIDER_VERIFICATION_REQUIRED" {
			t.Fatal(expired, e)
		}
		exec(`UPDATE configuration.advertising_proof_refresh_jobs SET next_attempt_at=clock_timestamp() WHERE policy_id=$1`, id)
		provider.fail.Store(true)
		if n, e := owner.RefreshProofs(ctx, 10); e == nil || n != 0 {
			t.Fatal("failed proof refresh extended expiry", n, e)
		}
		exec(`UPDATE configuration.advertising_proof_refresh_jobs SET next_attempt_at=clock_timestamp() WHERE policy_id=$1`, id)
		provider.fail.Store(false)
		owner.proofLifetime = 24 * time.Hour
		if n, e := owner.RefreshProofs(ctx, 10); e != nil || n != 1 {
			t.Fatal(n, e)
		}
		current, e := public.Placement(ctx, scope, "Android", short.Placement)
		if e != nil || !current.Enabled || current.Revision != 1 {
			t.Fatal("proof refresh changed policy revision", current, e)
		}
		provider.fail.Store(true)
		short.ExpectedRevision = 1
		short.Enabled = false
		a.ChangeID = uuid.NewString()
		if e = publish(a, id, short); e != nil {
			t.Fatal("provider outage blocked kill switch", e)
		}
		off, e := public.Placement(ctx, scope, "Android", short.Placement)
		if e != nil || off.Enabled || off.AppID != "" {
			t.Fatal(off, e)
		}
		provider.fail.Store(false)
	})
	t.Run("limiter-wait-rechecks-policy-consent-and-proof-even-on-denial", func(t *testing.T) {
		for _, denied := range []bool{false, true} {
			limiter := advertisingCallbackLimiter{allow: !denied, callback: func() { consent("ADVERTISING", "advertising-v1", false) }}
			guarded, _ := NewService(publicPool, time.Now, Options{AdmissionKey: options.AdmissionKey, DiagnosticLimiter: limiter})
			result, e := guarded.Placement(ctx, scope, "Android", "HOME_BANNER")
			if e != nil || result.Enabled || result.AppID != "" || result.AdmissionToken != "" || result.Reason != "ADVERTISING_CONSENT_REQUIRED" {
				t.Fatal("revoke during limiter wait returned stale enabled placement", denied, result, e)
			}
			consent("ADVERTISING", "advertising-v1", true)
		}
		p := examplePolicy()
		p.Placement = "SOCIAL_FEED_BANNER"
		id := uuid.NewString()
		a := auth
		a.ChangeID = uuid.NewString()
		if e = publish(a, id, p); e != nil {
			t.Fatal(e)
		}
		limiter := advertisingCallbackLimiter{allow: true, callback: func() {
			p.Enabled = false
			p.ExpectedRevision = 1
			a.ChangeID = uuid.NewString()
			if e = publish(a, id, p); e != nil {
				t.Fatal(e)
			}
		}}
		guarded, _ := NewService(publicPool, time.Now, Options{AdmissionKey: options.AdmissionKey, DiagnosticLimiter: limiter})
		if result, e := guarded.Placement(ctx, scope, "Android", p.Placement); !errors.Is(e, ErrConflict) || result.Enabled || result.AdUnitID != "" {
			t.Fatal("disable during limiter wait returned stale ad unit", result, e)
		}
	})
	t.Run("proof-expiry-during-limiter-and-stale-refresh-lease-fail-closed", func(t *testing.T) {
		p := examplePolicy()
		p.Placement = "CLASSIFIEDS_BANNER"
		id := uuid.NewString()
		a := auth
		a.ChangeID = uuid.NewString()
		owner.proofLifetime = time.Second
		if e = publish(a, id, p); e != nil {
			t.Fatal(e)
		}
		owner.proofLifetime = 24 * time.Hour
		guarded, _ := NewService(publicPool, time.Now, Options{AdmissionKey: options.AdmissionKey, DiagnosticLimiter: advertisingCallbackLimiter{allow: true, callback: func() { waitForProofExpiry(t, id) }}})
		result, e := guarded.Placement(ctx, scope, "Android", p.Placement)
		if e != nil || result.Enabled || result.AdmissionToken != "" || result.Reason != "PROVIDER_VERIFICATION_REQUIRED" {
			t.Fatal("expired proof survived limiter wait", result, e)
		}
		p.Placement = "SERVICE_DIRECTORY_BANNER"
		id = uuid.NewString()
		a.ChangeID = uuid.NewString()
		if e = publish(a, id, p); e != nil {
			t.Fatal(e)
		}
		exec(`UPDATE configuration.advertising_proof_refresh_jobs SET next_attempt_at=clock_timestamp()+interval '2 days'`)
		exec(`UPDATE configuration.advertising_proof_refresh_jobs SET next_attempt_at=clock_timestamp() WHERE policy_id=$1`, id)
		entered, release := make(chan struct{}), make(chan struct{})
		provider.mu.Lock()
		provider.verifyHook = func() { close(entered); <-release }
		provider.mu.Unlock()
		done := make(chan error, 1)
		go func() { _, e := owner.RefreshProofs(ctx, 1); done <- e }()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("refresh never reached provider outside transaction")
		}
		p.Enabled = false
		p.ExpectedRevision = 1
		a.ChangeID = uuid.NewString()
		if e = publish(a, id, p); e != nil {
			t.Fatal(e)
		}
		provider.mu.Lock()
		provider.verifyHook = nil
		provider.mu.Unlock()
		close(release)
		if e = <-done; e != nil {
			t.Fatal(e)
		}
		var count int
		if e = root.QueryRow(ctx, `SELECT count(*) FROM configuration.advertising_provider_proofs WHERE policy_id=$1`, id).Scan(&count); e != nil || count != 1 {
			t.Fatal("superseded refresh appended proof", count, e)
		}
	})
	t.Run("anonymous-retention-and-limiter-outage-do-not-reset-budget", func(t *testing.T) {
		value, e := public.Placement(ctx, scope, "Android", "HOME_BANNER")
		if e != nil {
			t.Fatal(e)
		}
		broken, _ := NewService(publicPool, time.Now, Options{AdmissionKey: options.AdmissionKey, DiagnosticLimiter: advertisingBrokenLimiter{}})
		if _, e = broken.RecordDiagnostic(ctx, scope, DiagnosticInput{value.AdmissionToken, "CLICK"}); !errors.Is(e, ErrUnavailable) {
			t.Fatal("limiter outage failed open", e)
		}
		exec(`INSERT INTO configuration.advertising_client_diagnostics(dedup_key,tenant_id,country,policy_id,policy_revision,event_kind,observed_day,received_at,retain_until)VALUES($1,$2,$3,$4,2,'LOAD_FAILED',(clock_timestamp()AT TIME ZONE 'UTC')::date-8,clock_timestamp()-interval '8 days',clock_timestamp()-interval '1 day')`, digest("synthetic old anonymous counter"), scope.TenantID, scope.Country, policyID)
		exec(`INSERT INTO configuration.advertising_diagnostic_day_budgets(policy_id,policy_revision,observed_day,used)VALUES($1,2,(clock_timestamp()AT TIME ZONE 'UTC')::date-8,1)`, policyID)
		if n, e := owner.PurgeDiagnostics(ctx, scope, 100); e != nil || n != 1 {
			t.Fatal(n, e)
		}
		if _, e = public.RecordDiagnostic(ctx, scope, DiagnosticInput{value.AdmissionToken, "CLICK"}); !errors.Is(e, ErrRateLimited) {
			t.Fatal("retention purge reopened current budget", e)
		}
		var count int
		if e = root.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries`).Scan(&count); e != nil || count != 0 {
			t.Fatal("ad estimates/diagnostics created reward money", count, e)
		}
	})
	t.Run("consent-revocation-serializes-and-authority-outage-fails-closed", func(t *testing.T) {
		fresh, e := public.Placement(ctx, scope, "Android", "HOME_BANNER")
		if e != nil {
			t.Fatal(e)
		}
		held, e := root.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer held.Rollback(ctx)
		if _, e = held.Exec(ctx, `INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)SELECT $1,$2,'ADVERTISING',false,'advertising-v1',clock_timestamp(),max(version)+1 FROM identity.consent_evidence WHERE identity_id=$2 AND purpose='ADVERTISING'`, uuid.NewString(), scope.SubjectID); e != nil {
			t.Fatal(e)
		}
		done := make(chan error, 1)
		go func() {
			_, e := public.RecordDiagnostic(ctx, scope, DiagnosticInput{fresh.AdmissionToken, "CLICK"})
			done <- e
		}()
		blocked := false
		until := time.Now().Add(time.Second)
		for time.Now().Before(until) {
			root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database()AND wait_event_type='Lock'AND query LIKE '%pg_advisory_xact_lock_shared%')`).Scan(&blocked)
			if blocked {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !blocked {
			t.Fatal("admission ignored consent writer lock")
		}
		if e = held.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		if e = <-done; !errors.Is(e, ErrForbidden) {
			t.Fatal("revoked advertising consent recorded diagnostic", e)
		}
		consent("ADVERTISING", "advertising-v1", true)
		exec(`REVOKE SELECT ON identity.advertising_subject_authority FROM planext4u_commerce_runtime`)
		if e = public.Ready(ctx); !errors.Is(e, ErrUnavailable) {
			t.Fatal("Ready ignored revoked authority read", e)
		}
		if _, e = public.Placement(ctx, scope, "Android", "HOME_BANNER"); !errors.Is(e, ErrUnavailable) {
			t.Fatal("missing consent authority failed open", e)
		}
		exec(`GRANT SELECT ON identity.advertising_subject_authority TO planext4u_commerce_runtime`)
		exec(`REVOKE INSERT ON configuration.advertising_report_rows FROM planext4u_admin_runtime`)
		if e = owner.Ready(ctx); !errors.Is(e, ErrUnavailable) {
			t.Fatal("Ready ignored missing report append authority", e)
		}
		exec(`GRANT INSERT ON configuration.advertising_report_rows TO planext4u_admin_runtime`)
		if e = owner.Ready(ctx); e != nil {
			t.Fatal("restored read/write authority did not recover readiness", e)
		}

		exec(`UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, scope.SubjectID)
		if _, e = public.Placement(ctx, scope, "Android", "HOME_BANNER"); !errors.Is(e, ErrForbidden) {
			t.Fatal("disabled identity received ads", e)
		}
	})
	t.Run("immutable-evidence-prevents-destructive-owner-rollback", func(t *testing.T) {
		base := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
		if base == "" {
			base = "../../migrations"
		}
		for _, file := range []string{"configuration/000015_advertising_monetization.down.sql", "identity/000014_advertising_consent_authority.down.sql"} {
			raw, readErr := os.ReadFile(filepath.Join(base, file))
			if readErr != nil {
				t.Fatal(readErr)
			}
			tx, beginErr := root.Begin(ctx)
			if beginErr != nil {
				t.Fatal(beginErr)
			}
			_, downErr := tx.Exec(ctx, string(raw))
			tx.Rollback(ctx)
			if downErr == nil {
				t.Fatal("evidence-bearing migration rolled back", file)
			}
		}
		if e = owner.Ready(ctx); e != nil {
			t.Fatal("failed rollback damaged live authority", e)
		}
	})

}

type advertisingBrokenLimiter struct{}

func (advertisingBrokenLimiter) Allow(context.Context, string) (bool, time.Duration, error) {
	return false, 0, errors.New("limiter unavailable")
}

type advertisingCallbackLimiter struct {
	allow    bool
	callback func()
}

func (l advertisingCallbackLimiter) Allow(context.Context, string) (bool, time.Duration, error) {
	l.callback()
	return l.allow, 0, nil
}
