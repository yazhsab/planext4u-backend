//go:build integration

package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/adminshell"
	"github.com/yazhsab/planext4u-backend/internal/audit"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/governance"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

type retainedAdminGovernance struct{}

func (retainedAdminGovernance) Dashboard(governance.Actor) (governance.Dashboard, error) {
	return governance.Dashboard{}, nil
}

type retainedAdminActor struct {
	principal adminops.Principal
	cookie    *http.Cookie
	csrf      string
}

func TestPostgresCatalogRetainedReturnsAdminHTTPRequiresLiveApprovalAndScopedEvidence(t *testing.T) {
	ctx, owner := integrationfixture.Database(t, "CATALOG_RETAINED_ADMIN_DATABASE_TEST_URL")
	poolConfig := owner.Config().Copy()
	poolConfig.MaxConns = 1
	poolConfig.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, `SET ROLE planext4u_admin_runtime`)
		return e
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	f := newPGPlaceFixture(t, owner)
	installQcommerceFixture(t, ctx, f)
	finance, _ := franchise.NewService(pool, f.clock)
	governed := franchise.Authorization{TenantID: f.scope.TenantID, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Synthetic original purchase cost authority for admin acceptance"}
	apply := func(action, target string, payload any) {
		t.Helper()
		governed.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(payload)
		if e := finance.Apply(ctx, governed, action, target, raw); e != nil {
			t.Fatal(action, e)
		}
	}
	master, mini, micro := uuid.NewString(), uuid.NewString(), uuid.NewString()
	apply(franchise.CreateCenter, master, franchise.Center{ID: master, Tier: "MASTER", Name: "Synthetic source master", PostalCodes: []string{"600001"}})
	apply(franchise.CreateCenter, mini, franchise.Center{ID: mini, ParentID: master, Tier: "MINI", Name: "Synthetic source mini", PostalCodes: []string{"600001"}})
	apply(franchise.CreateCenter, micro, franchise.Center{ID: micro, ParentID: mini, Tier: "MICRO", Name: "Synthetic source micro", PostalCodes: []string{"600001"}})
	cash, _ := walletcash.NewService(owner, f.payments, f.clock)
	cash.SetPayerResolver(func(context.Context, walletcash.Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic financial source customer"}, nil
	})
	f.service.deps.CashWallet = cash
	topup, _, err := cash.CreateTopup(ctx, cashScope(f.scope), "retained-admin-real-funding", walletcash.TopupRequest{AmountMinor: 8000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
	if err != nil || topup.Payment == nil {
		t.Fatal(err)
	}
	f.capture(t, *topup.Payment)
	funding, _ := f.payments.Get(paymentScope(f.scope), topup.Payment.ID)
	if err = cash.ApplyProviderOutcome(ctx, funding); err != nil {
		t.Fatal(err)
	}
	q, _, err := f.service.Quote(ctx, f.scope, "retained-admin-purchased-quote", QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: 400, CashWalletMinor: 8000})
	if err != nil {
		t.Fatal(err)
	}
	placed, _, err := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay)
	if err != nil {
		t.Fatal(err)
	}
	f.capture(t, placed.Payment)
	paid, _ := f.payments.Get(paymentScope(f.scope), placed.Payment.ID)
	if err = f.service.ApplyProviderOutcome(ctx, "retained-admin-original-capture", paid); err != nil {
		t.Fatal(err)
	}
	current, _ := f.orders.Get(orderScope(f.scope), placed.Order.ID)
	current = completeCashOrder(t, f, current)
	apply(franchise.RecordProfit, current.ID, franchise.ProfitRecord{SourceKind: franchise.SourceCatalog, SourceID: current.ID, MicroCenterID: micro, Costs: franchise.Costs{COGSMinor: 10000}, EvidenceReference: "independently-audited-original-costs"})
	requested, _, err := f.orders.RequestReturn(orderScope(f.scope), "retained-admin-return-request", current.ID, current.Revision, []order.ReturnLine{{VariantID: current.Snapshot.Lines[0].VariantID, Quantity: 1}}, "Synthetic original unit inspected and returned")
	if err != nil {
		t.Fatal(err)
	}
	result, _, err := f.service.ApproveReturn(ctx, f.scope, "retained-admin-return-approval", requested.ID, requested.Revision, "Synthetic actual unit recovery")
	if err != nil {
		t.Fatal(err)
	}
	allocation, err := f.payments.GetRefundAllocation(ctx, paymentScope(f.scope), placed.Payment.ID, "return-"+result.Order.Return.ID)
	if err != nil {
		t.Fatal(err)
	}
	applyCashRefundEvent(t, f, paid, allocation.ProviderRefundReference, allocation.Amount.AmountMinor)
	if _, _, err = f.service.FinalizeProviderRefund("retained-admin-refund-finalized", placed.Payment.ID); err != nil {
		t.Fatal(err)
	}
	if n, e := f.service.RecoverReturns(ctx, 10); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	live, _ := adminpolicy.NewService(pool, f.clock)
	fallback := adminops.ExecuteFunc(func(adminops.Principal, adminops.Change) error { return adminops.ErrForbidden })
	policyExecutor, _ := adminpolicy.NewExecutor(live, fallback)
	financialExecutor, _ := adminops.NewFranchiseExecutor(finance, fallback, f.clock)
	financialExecutor.SetRetainedCostAuthorizer(live)
	router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainFranchise: financialExecutor, adminops.DomainPolicy: policyExecutor})
	ops, _ := adminops.NewPostgresService(pool, f.clock, router)
	repository, _ := audit.NewPostgresRepository(pool)
	audits, _ := audit.NewService(repository, f.clock)
	sessions, _ := adminshell.NewMemorySessionStore(f.clock)
	handler, err := adminshell.NewHandler(adminshell.Config{Sessions: sessions, Audit: audits, Operations: ops, Governance: retainedAdminGovernance{}, RetainedReturns: finance, Franchise: finance, Policy: live, Clock: f.clock, AllowedOrigins: []string{"https://admin.planext4u.net"}, RequireMFA: true})
	if err != nil {
		t.Fatal(err)
	}
	actor := func(tenant, country string, roles []adminshell.Role, age time.Duration) retainedAdminActor {
		t.Helper()
		p := adminshell.Principal{TenantID: tenant, SubjectID: uuid.NewString(), SessionID: uuid.NewString(), DisplayName: "Synthetic financial administrator", SelectedCountry: country, AllowedCountries: []string{"IN", "NG"}, Roles: roles, AuthMethods: []string{"webauthn"}, AuthenticatedAt: f.clock().Add(age)}
		token, e := sessions.Issue(p, time.Hour)
		if e != nil {
			t.Fatal(e)
		}
		rec := httptest.NewRecorder()
		if e = adminshell.SetSessionCookie(rec, token, f.clock().Add(time.Hour)); e != nil {
			t.Fatal(e)
		}
		cookie := rec.Result().Cookies()[0]
		probe := httptest.NewRequest("GET", "/", nil)
		probe.AddCookie(cookie)
		resolved, e := sessions.Resolve(probe)
		if e != nil {
			t.Fatal(e)
		}
		return retainedAdminActor{cookie: cookie, csrf: resolved.CSRFToken, principal: adminops.Principal{TenantID: tenant, Country: country, SubjectID: p.SubjectID, Roles: []string{string(roles[0])}, Capabilities: adminpolicy.DefaultAccess([]string{string(roles[0])}, false).Capabilities, AuthenticatedAt: p.AuthenticatedAt, AuthMethods: p.AuthMethods}}
	}
	requester := actor(f.scope.TenantID, "IN", []adminshell.Role{adminshell.RoleSuperAdmin}, 0)
	reviewer := actor(f.scope.TenantID, "IN", []adminshell.Role{adminshell.RoleSuperAdmin}, 0)
	alternate := actor(f.scope.TenantID, "IN", []adminshell.Role{adminshell.RoleSuperAdmin}, 0)
	call := func(method, path string, a retainedAdminActor, body any, csrf, origin, key string) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, bytes.NewReader(raw))
		if a.cookie != nil {
			r.AddCookie(a.cookie)
		}
		r.Header.Set("X-CSRF-Token", csrf)
		r.Header.Set("Origin", origin)
		r.Header.Set("X-Correlation-ID", key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	get := func(path string, a retainedAdminActor) *httptest.ResponseRecorder {
		return call("GET", path, a, nil, "", "", "")
	}
	jobsPath := "/admin/api/v1/franchise/retained-returns"
	previewPath := jobsPath + "/" + current.ID + "/preview"
	if w := get(jobsPath, retainedAdminActor{}); w.Code != 401 {
		t.Fatal(w.Code)
	}
	view := get(previewPath, requester)
	if view.Code != 200 || view.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("scoped actual source preview", view.Code, view.Body.String())
	}
	var preview franchise.RetainedReturnPreview
	if err = json.Unmarshal(view.Body.Bytes(), &preview); err != nil || preview.SourceID != current.ID || preview.ReturnedMinor != 10000 || preview.CostRevision != 1 {
		t.Fatal(preview, err)
	}
	for _, private := range []string{"customer_id", "payment_id", "wallet_debit_id", "cash_debit_id", "original_authority", "source_snapshot"} {
		if strings.Contains(view.Body.String(), private) {
			t.Fatal("private proof escaped admin preview", private)
		}
	}
	for _, path := range []string{jobsPath + "?country=NG", previewPath + "?tenant_id=other", jobsPath + "/invalid/preview"} {
		if w := get(path, requester); w.Code != 422 {
			t.Fatal("untrusted scope selector", w.Code)
		}
	}
	outsider := actor(uuid.NewString(), "IN", []adminshell.Role{adminshell.RoleSuperAdmin}, 0)
	if w := get(previewPath, outsider); w.Code != 409 || strings.Contains(w.Body.String(), current.ID) {
		t.Fatal("cross-tenant source leak", w.Code)
	}
	foreign := actor(f.scope.TenantID, "NG", []adminshell.Role{adminshell.RoleSuperAdmin}, 0)
	if w := get(previewPath, foreign); w.Code != 409 {
		t.Fatal("cross-country source leak", w.Code)
	}
	zero, cogs := int64(0), int64(2500)
	payload := franchise.RetainedCostApproval{SourceID: current.ID, ExpectedRevision: 0, ExpectedCostRevision: preview.CostRevision, ReturnFingerprint: preview.ReturnFingerprint, Costs: franchise.ExplicitRetainedCosts{COGSMinor: &cogs, SupplierPayablesMinor: &zero, OperatingExpensesMinor: &zero, DeliverySubsidiesMinor: &zero, TaxesMinor: &zero}, EvidenceReference: "independent-retained-cost-invoice"}
	proposal := map[string]any{"domain": "FRANCHISE", "action": franchise.ApproveRetainedCosts, "target_id": current.ID, "reason": "Independent actual retained cost approval", "payload": payload}
	for _, headers := range [][2]string{{"", "https://admin.planext4u.net"}, {requester.csrf, "https://outside.example"}} {
		if w := call("POST", "/admin/api/v1/operations", requester, proposal, headers[0], headers[1], uuid.NewString()); w.Code != 403 {
			t.Fatal("unsafe proposal reached governance", w.Code)
		}
	}
	stale := actor(f.scope.TenantID, "IN", []adminshell.Role{adminshell.RoleSuperAdmin}, -10*time.Minute)
	if w := call("POST", "/admin/api/v1/operations", stale, proposal, stale.csrf, "https://admin.planext4u.net", uuid.NewString()); w.Code != 403 {
		t.Fatal("stale MFA proposed financial authority", w.Code)
	}
	post := func(a retainedAdminActor, path string, body any, key string) *httptest.ResponseRecorder {
		return call("POST", path, a, body, a.csrf, "https://admin.planext4u.net", key)
	}
	key := uuid.NewString()
	pendingResponse := post(requester, "/admin/api/v1/operations", proposal, key)
	if pendingResponse.Code != 201 {
		t.Fatal(pendingResponse.Code, pendingResponse.Body.String())
	}
	var pending adminops.Change
	if e := json.Unmarshal(pendingResponse.Body.Bytes(), &pending); e != nil || pending.Status != adminops.StatusPending || pending.Risk != adminops.RiskHigh {
		t.Fatal(pending, e)
	}
	approvalPath := "/admin/api/v1/operations/" + pending.ID + "/approve"
	approval := map[string]any{"expected_revision": pending.Revision}
	if w := post(requester, approvalPath, approval, uuid.NewString()); w.Code != 409 {
		t.Fatal("self approval", w.Code)
	}
	if w := post(stale, approvalPath, approval, uuid.NewString()); w.Code != 403 {
		t.Fatal("stale reviewer", w.Code)
	}
	if w := post(foreign, approvalPath, approval, uuid.NewString()); w.Code != 404 {
		t.Fatal("wrong-country approval", w.Code)
	}
	// A second administrator cannot activate an unconfigured module by merely
	// approving a proposal. The explicit runtime switch is checked at execution.
	if w := post(reviewer, approvalPath, approval, uuid.NewString()); w.Code < 400 {
		t.Fatal("disabled authority executed", w.Code)
	}
	var count int
	if e := owner.QueryRow(ctx, `SELECT count(*) FROM fulfillment.franchise_retained_cost_authorities WHERE tenant_id=$1`, f.scope.TenantID).Scan(&count); e != nil || count != 0 {
		t.Fatal("proposal or disabled approval changed costs", count, e)
	}
	if err = finance.EnableRetainedReturns(ctx); err != nil {
		t.Fatal(err)
	}
	bind := func(subject string) {
		t.Helper()
		cmd := adminops.Command{Domain: adminops.DomainPolicy, Action: adminpolicy.SetAdminRoles, TargetID: subject, Reason: "Revoke financial authority before independent dispatch", CorrelationID: uuid.NewString(), Payload: map[string]any{"subject_id": subject, "roles": []string{adminpolicy.Viewer}, "expected_revision": 0}}
		change, e := ops.Submit(requester.principal, cmd)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = ops.Approve(alternate.principal, change.ID, change.Revision); e != nil {
			t.Fatal(e)
		}
	}
	bind(reviewer.principal.SubjectID)
	if w := get(jobsPath, reviewer); w.Code != 403 {
		t.Fatal("revoked reviewer retained finance reads", w.Code)
	}
	if w := post(reviewer, approvalPath, approval, uuid.NewString()); w.Code != 403 {
		t.Fatal("session-era publisher survived live revocation", w.Code)
	}
	approved := post(alternate, approvalPath, approval, uuid.NewString())
	if approved.Code != 200 {
		t.Fatal("valid independent approval", approved.Code, approved.Body.String())
	}
	// The proposal replay is a receipt lookup, never another authority version.
	replay := post(requester, "/admin/api/v1/operations", proposal, key)
	if replay.Code != 201 {
		t.Fatal(replay.Code)
	}
	if e := owner.QueryRow(ctx, `SELECT count(*) FROM fulfillment.franchise_retained_cost_authorities WHERE tenant_id=$1`, f.scope.TenantID).Scan(&count); e != nil || count != 1 {
		t.Fatal("governed replay duplicated authority", count, e)
	}
	if n, e := finance.ProcessRetainedReturns(ctx, 10); e != nil || n != 1 {
		t.Fatal("approved work did not apply with owner MaxConns1", n, e)
	}
	jobs := get(jobsPath, requester)
	var workspace adminshell.RetainedReturnWorkspace
	if jobs.Code != 200 || json.Unmarshal(jobs.Body.Bytes(), &workspace) != nil || !workspace.Enabled || len(workspace.Jobs) != 1 || workspace.Jobs[0].State != "APPLIED" || workspace.Jobs[0].ReplacementBatchID != "" {
		t.Fatal("cost-only accounting result misreported", jobs.Code, jobs.Body.String())
	}
	view = get(previewPath, requester)
	if json.Unmarshal(view.Body.Bytes(), &preview) != nil || preview.CostRevision != 2 || preview.AuthorityRevision != 1 || !preview.AuthorityActive {
		t.Fatal("applied cost authority not visible", view.Code)
	}
	// Requester revocation is rechecked as well as the reviewer's current role.
	requester2 := actor(f.scope.TenantID, "IN", []adminshell.Role{adminshell.RoleSuperAdmin}, 0)
	payload.ExpectedRevision, payload.ExpectedCostRevision = preview.AuthorityRevision, preview.CostRevision
	proposal["payload"] = payload
	response := post(requester2, "/admin/api/v1/operations", proposal, uuid.NewString())
	var second adminops.Change
	if response.Code != 201 || json.Unmarshal(response.Body.Bytes(), &second) != nil {
		t.Fatal(response.Code)
	}
	bind(requester2.principal.SubjectID)
	if w := post(alternate, "/admin/api/v1/operations/"+second.ID+"/approve", map[string]any{"expected_revision": second.Revision}, uuid.NewString()); w.Code != 403 {
		t.Fatal("revoked requester funded new authority", w.Code)
	}
	if e := owner.QueryRow(ctx, `SELECT count(*) FROM fulfillment.franchise_retained_cost_authorities WHERE tenant_id=$1`, f.scope.TenantID).Scan(&count); e != nil || count != 1 {
		t.Fatal("revoked requester changed financial authority", count, e)
	}
	for _, mode := range []string{"policy-revocation-after-dispatch", "mfa-expiry-after-policy-lock-wait"} {
		t.Run(mode, func(t *testing.T) {
			f.now.Store(time.Now().UTC().UnixNano())
			age := time.Duration(0)
			if mode == "mfa-expiry-after-policy-lock-wait" {
				age = -5*time.Minute + 750*time.Millisecond
			}
			lateReviewer := actor(f.scope.TenantID, "IN", []adminshell.Role{adminshell.RoleSuperAdmin}, age)
			pendingResponse := post(requester, "/admin/api/v1/operations", proposal, uuid.NewString())
			var deferred adminops.Change
			if pendingResponse.Code != 201 || json.Unmarshal(pendingResponse.Body.Bytes(), &deferred) != nil {
				t.Fatal(pendingResponse.Code)
			}
			blocker, e := owner.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer blocker.Rollback(ctx)
			if _, e = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('admin-policy:GLOBAL:*',0))`); e != nil {
				t.Fatal(e)
			}
			if mode == "policy-revocation-after-dispatch" {
				if _, e = blocker.Exec(ctx, `INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at) VALUES($1,'IN',$2,ARRAY['VIEWER'],1,clock_timestamp())`, f.scope.TenantID, lateReviewer.principal.SubjectID); e != nil {
					t.Fatal(e)
				}
			}
			finished := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				finished <- post(lateReviewer, "/admin/api/v1/operations/"+deferred.ID+"/approve", map[string]any{"expected_revision": deferred.Revision}, uuid.NewString())
			}()
			waiting := false
			until := time.Now().Add(2 * time.Second)
			for time.Now().Before(until) {
				if e = owner.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock' AND wait_event='advisory' AND query LIKE '%pg_advisory_xact_lock_shared%')`).Scan(&waiting); e != nil {
					t.Fatal(e)
				}
				if waiting {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if !waiting {
				t.Fatal("approval did not reach held transaction-bound policy guard")
			}
			if mode == "mfa-expiry-after-policy-lock-wait" {
				remaining := time.Until(lateReviewer.principal.AuthenticatedAt.Add(5*time.Minute + 100*time.Millisecond))
				if remaining > 0 {
					time.Sleep(remaining)
				}
			}
			if e = blocker.Commit(ctx); e != nil {
				t.Fatal(e)
			}
			result := <-finished
			if result.Code < 400 {
				t.Fatal("stale policy/MFA crossed financial effect boundary", result.Code)
			}
			if e = owner.QueryRow(ctx, `SELECT count(*) FROM fulfillment.franchise_retained_cost_authorities WHERE tenant_id=$1`, f.scope.TenantID).Scan(&count); e != nil || count != 1 {
				t.Fatal("late guard produced an authority effect", count, e)
			}
		})
	}
	revoke := map[string]any{"domain": "FRANCHISE", "action": franchise.RevokeRetainedCosts, "target_id": current.ID, "reason": "Independently revoke retained costs for reconciliation", "payload": franchise.RetainedCostRevocation{SourceID: current.ID, ExpectedRevision: 1}}
	r := post(requester, "/admin/api/v1/operations", revoke, uuid.NewString())
	var revocation adminops.Change
	if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &revocation) != nil {
		t.Fatal(r.Code)
	}
	if w := post(alternate, "/admin/api/v1/operations/"+revocation.ID+"/approve", map[string]any{"expected_revision": revocation.Revision}, uuid.NewString()); w.Code != 200 {
		t.Fatal("governed revocation failed", w.Code, w.Body.String())
	}
	view = get(previewPath, requester)
	if json.Unmarshal(view.Body.Bytes(), &preview) != nil || preview.AuthorityActive || preview.AuthorityRevision != 2 {
		t.Fatal("revoked source still appeared active", view.Code)
	}
	if _, e := finance.PreviewRetainedReturn(ctx, uuid.NewString(), "IN", current.ID); !errors.Is(e, franchise.ErrIncomplete) {
		t.Fatal("direct reader escaped server scope", e)
	}
}
