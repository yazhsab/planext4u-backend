package adminshell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

const (
	vendorBankTestTenant   = "11111111-1111-4111-8111-111111111111"
	vendorBankTestAdmin    = "22222222-2222-4222-8222-222222222222"
	vendorBankTestProposal = "33333333-3333-4333-8333-3333333333ab"
	vendorBankTestVendor   = "44444444-4444-4444-8444-4444444444ab"
	vendorBankTestSession  = "55555555-5555-4555-8555-555555555555"
	vendorBankNilUUID      = "00000000-0000-0000-0000-000000000000"
	vendorBankReviewPath   = "/admin/api/v1/vendor-bank-replacement-requests/"
)

type vendorBankBoundaryPolicy struct {
	PolicyReader
	access    adminpolicy.Access
	phase     string
	submitter adminops.Principal
	change    adminops.Change
}

func (p *vendorBankBoundaryPolicy) Evaluate(context.Context, string, string, string, []string) (adminpolicy.Access, error) {
	return p.access, nil
}

func (p *vendorBankBoundaryPolicy) Authorize(_ context.Context, phase string, principal adminops.Principal, change adminops.Change) (adminops.Principal, error) {
	p.phase, p.submitter, p.change = phase, principal, change
	return principal, adminops.ErrForbidden
}

func (p *vendorBankBoundaryPolicy) AuthorizeVendorBankReplacement(context.Context, pgx.Tx, adminops.Principal, adminops.Change) error {
	return adminops.ErrForbidden
}

func (p *vendorBankBoundaryPolicy) AuthorizeVendorBankReplacementQueue(context.Context, pgx.Tx, adminops.Principal) error {
	return adminops.ErrForbidden
}

type vendorBankReviewProbe struct {
	calls                     int
	tenant, country, proposal string
	err                       error
}

func (p *vendorBankReviewProbe) Review(_ context.Context, tenant, country, proposal string) (supply.VendorBankReplacementReview, error) {
	p.calls++
	p.tenant, p.country, p.proposal = tenant, country, proposal
	if p.err != nil {
		return supply.VendorBankReplacementReview{}, p.err
	}
	if tenant != vendorBankTestTenant || country != "IN" || proposal != vendorBankTestProposal {
		return supply.VendorBankReplacementReview{}, supply.ErrNotFound
	}
	return supply.VendorBankReplacementReview{VendorID: vendorBankTestVendor, CurrentLast4: "1234", CurrentApplicationRevision: 7,
		VendorBankReplacementProposal: supply.VendorBankReplacementProposal{ID: proposal, VerificationSessionID: vendorBankTestSession,
			ExpectedApplicationRevision: 7, CandidateLast4: "9876", Status: "PENDING_APPROVAL", CreatedAt: testNow, UpdatedAt: testNow}}, nil
}

func (p *vendorBankReviewProbe) ListPending(context.Context, string, string, string, int, func(context.Context, pgx.Tx) error) (supply.VendorBankReplacementReviewPage, error) {
	return supply.VendorBankReplacementReviewPage{}, supply.ErrForbidden
}

type vendorBankInertDependencies struct {
	AuditReader
	GovernanceService
}

func vendorBankBoundaryConfig(t *testing.T, enabled bool, reader VendorBankReplacementReader) (Config, *MemorySessionStore, *vendorBankBoundaryPolicy, *atomic.Int32) {
	t.Helper()
	clock := func() time.Time { return testNow }
	store, err := NewMemorySessionStore(clock)
	if err != nil {
		t.Fatal(err)
	}
	poolCfg, err := pgxpool.ParseConfig("postgres://fixture@127.0.0.1:1/never_connected")
	if err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	poolCfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("a request unexpectedly reached PostgreSQL")
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), poolCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	executor, err := adminops.NewPostgresDomainExecutor(pool, clock)
	if err != nil {
		t.Fatal(err)
	}
	operations, err := adminops.NewPostgresService(pool, clock, executor)
	if err != nil {
		t.Fatal(err)
	}
	policy := &vendorBankBoundaryPolicy{access: adminpolicy.Access{Managed: true, Roles: []string{adminpolicy.SuperAdmin},
		Capabilities: map[string]bool{CapabilityShellRead: true, CapabilityOperationsRead: true, adminops.CapabilityPolicy: true},
		Permissions: []adminpolicy.Permission{{Section: adminpolicy.PartnerHub, Action: adminpolicy.Read, Allowed: true},
			{Section: adminpolicy.IntegrationHub, Action: adminpolicy.Read, Allowed: true}}}}
	if enabled {
		owner, err := supply.NewVendorBankReplacementService(pool)
		if err != nil {
			t.Fatal(err)
		}
		if err := operations.EnableVendorBankReplacement(owner, policy); err != nil {
			t.Fatal(err)
		}
	}
	deps := &vendorBankInertDependencies{}
	return Config{Sessions: store, Audit: deps, Governance: deps, Operations: operations, Clock: clock,
		AllowedOrigins: []string{"https://admin.planext4u.net"}, RequireMFA: true,
		Policy: policy, VendorBankReplacements: reader}, store, policy, &dials
}

func vendorBankBoundarySession(t *testing.T, store *MemorySessionStore, tenant, country string, age time.Duration, mfa bool) string {
	t.Helper()
	p := testPrincipal(RoleSuperAdmin)
	p.TenantID, p.SubjectID, p.SelectedCountry, p.AllowedCountries = tenant, vendorBankTestAdmin, country, []string{"IN", "NG"}
	p.AuthenticatedAt = testNow.Add(-age)
	if !mfa {
		p.AuthMethods = []string{"password"}
	}
	return issue(t, store, p)
}

func TestVendorBankReplacementReviewMountAuthorizationAndMasking(t *testing.T) {
	off, offStore, _, _ := vendorBankBoundaryConfig(t, false, nil)
	disabled, err := NewHandler(off)
	if err != nil {
		t.Fatal(err)
	}
	path := vendorBankReviewPath + vendorBankTestProposal
	offToken := vendorBankBoundarySession(t, offStore, vendorBankTestTenant, "IN", time.Minute, true)
	if r := serve(disabled, http.MethodGet, path, nil, offToken, "", ""); r.Code != http.StatusNotFound {
		t.Fatalf("disabled exact-proposal route is visible: HTTP %d", r.Code)
	}
	reader := &vendorBankReviewProbe{}
	cfg, store, policy, dials := vendorBankBoundaryConfig(t, true, reader)
	withoutPolicy := cfg
	withoutPolicy.Policy = nil
	if _, err := NewHandler(withoutPolicy); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("review route mounted without a live permission reader")
	}
	h, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	assertStatusAndCode(t, serve(h, http.MethodGet, path, nil, "", "", ""), http.StatusUnauthorized, "ADMIN_AUTHENTICATION_REQUIRED")
	token := vendorBankBoundarySession(t, store, vendorBankTestTenant, "IN", time.Minute, false)
	assertStatusAndCode(t, serve(h, http.MethodGet, path, nil, token, "", ""), http.StatusForbidden, "ADMIN_MFA_REQUIRED")
	token = vendorBankBoundarySession(t, store, vendorBankTestTenant, "IN", time.Minute, true)
	allowed := policy.access
	policy.access.Permissions = allowed.Permissions[:1]
	assertStatusAndCode(t, serve(h, http.MethodGet, path, nil, token, "", ""), http.StatusForbidden, "ADMIN_PERMISSION_FORBIDDEN")
	policy.access = allowed
	policy.access.Capabilities = map[string]bool{CapabilityShellRead: true, CapabilityOperationsRead: true}
	assertStatusAndCode(t, serve(h, http.MethodGet, path, nil, token, "", ""), http.StatusForbidden, "ADMIN_ROLE_FORBIDDEN")
	policy.access = allowed
	if r := serve(h, http.MethodPost, path, nil, token, resolveCSRF(t, store, token), "https://admin.planext4u.net"); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("direct mutation method matched the read-only proposal route: HTTP %d", r.Code)
	}
	for _, invalid := range []string{path + "?country=IN", path + "?tenant_id=" + vendorBankTestTenant,
		vendorBankReviewPath + strings.ToUpper(vendorBankTestProposal), vendorBankReviewPath + "not-a-uuid", vendorBankReviewPath + vendorBankNilUUID} {
		assertStatusAndCode(t, serve(h, http.MethodGet, invalid, nil, token, "", ""), http.StatusUnprocessableEntity, "VENDOR_BANK_REPLACEMENT_INVALID")
	}
	ng := vendorBankBoundarySession(t, store, vendorBankTestTenant, "NG", time.Minute, true)
	assertStatusAndCode(t, serve(h, http.MethodGet, path, nil, ng, "", ""), http.StatusNotFound, "VENDOR_BANK_REPLACEMENT_NOT_FOUND")
	if reader.calls != 0 {
		t.Fatal("a denied review touched the owner read")
	}
	outside := vendorBankBoundarySession(t, store, "66666666-6666-4666-8666-666666666666", "IN", time.Minute, true)
	assertStatusAndCode(t, serve(h, http.MethodGet, path, nil, outside, "", ""), http.StatusNotFound, "VENDOR_BANK_REPLACEMENT_NOT_FOUND")
	token = vendorBankBoundarySession(t, store, vendorBankTestTenant, "IN", time.Minute, true)
	r := serve(h, http.MethodGet, path, nil, token, "", "")
	if r.Code != http.StatusOK || r.Header().Get("Cache-Control") != "no-store" ||
		reader.calls != 2 || reader.tenant != vendorBankTestTenant || reader.country != "IN" || reader.proposal != vendorBankTestProposal {
		t.Fatalf("exact proposal read lost its bound scope: HTTP %d, calls %d", r.Code, reader.calls)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(r.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	fields := []string{"id", "expected_application_revision", "status", "candidate_last4", "created_at", "updated_at",
		"vendor_id", "current_last4", "current_application_revision"}
	for _, field := range fields {
		if _, ok := body[field]; !ok {
			t.Fatalf("masked response omitted %s", field)
		}
	}
	if len(body) != len(fields) || string(body["candidate_last4"]) != `"9876"` || string(body["current_last4"]) != `"1234"` ||
		strings.Contains(r.Body.String(), vendorBankTestSession) {
		t.Fatal("masked response exposed owner-only verification details")
	}
	reader.err = errors.New("private provider account identifier")
	r = serve(h, http.MethodGet, path, nil, token, "", "")
	assertStatusAndCode(t, r, http.StatusServiceUnavailable, "VENDOR_BANK_REPLACEMENT_UNAVAILABLE")
	if strings.Contains(r.Body.String(), reader.err.Error()) || dials.Load() != 0 {
		t.Fatal("review leaked owner errors or opened an unrelated database connection")
	}
}

func TestVendorBankReplacementOperationRejectsUntrustedTermsBeforePersistence(t *testing.T) {
	cfg, store, policy, dials := vendorBankBoundaryConfig(t, true, &vendorBankReviewProbe{})
	h, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	token := vendorBankBoundarySession(t, store, vendorBankTestTenant, "IN", time.Minute, true)
	csrf := resolveCSRF(t, store, token)
	submit := func(h http.Handler, token, csrf, target, payload string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"domain":"POLICY","action":"REPLACE_VENDOR_BANK_DESTINATION","target_id":%q,"reason":"Review vendor bank replacement","payload":%s}`, target, payload)
		return serve(h, http.MethodPost, "/admin/api/v1/operations", []byte(body), token, csrf, "https://admin.planext4u.net")
	}
	exact := fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":7}`, vendorBankTestProposal)
	assertStatusAndCode(t, submit(h, token, "", vendorBankTestVendor, exact), http.StatusForbidden, "ADMIN_CSRF_INVALID")
	for _, payload := range []string{
		fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":7,"replacement_bank_reference":"untrusted"}`, vendorBankTestProposal),
		fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":7,"verification_session_id":"untrusted"}`, vendorBankTestProposal),
		fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":7,"account_number":"untrusted"}`, vendorBankTestProposal),
		fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":"7"}`, vendorBankTestProposal),
		fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":7.5}`, vendorBankTestProposal),
		fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":0}`, vendorBankTestProposal),
		fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":9223372036854775807}`, vendorBankTestProposal),
		fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":7}`, strings.ToUpper(vendorBankTestProposal)),
		fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":7}`, vendorBankNilUUID),
		fmt.Sprintf(`{"proposal_id":%q}`, vendorBankTestProposal),
	} {
		assertStatusAndCode(t, submit(h, token, csrf, vendorBankTestVendor, payload), http.StatusUnprocessableEntity, "ADMIN_OPERATION_INVALID")
	}
	assertStatusAndCode(t, submit(h, token, csrf, strings.ToUpper(vendorBankTestVendor), exact), http.StatusUnprocessableEntity, "ADMIN_OPERATION_INVALID")
	assertStatusAndCode(t, submit(h, token, csrf, vendorBankNilUUID, exact), http.StatusUnprocessableEntity, "ADMIN_OPERATION_INVALID")
	stale := vendorBankBoundarySession(t, store, vendorBankTestTenant, "IN", 6*time.Minute, true)
	assertStatusAndCode(t, submit(h, stale, resolveCSRF(t, store, stale), vendorBankTestVendor, exact), http.StatusForbidden, "ADMIN_FRESH_MFA_REQUIRED")
	if policy.phase != "" || dials.Load() != 0 {
		t.Fatal("invalid operation terms reached policy or persistence")
	}
	token = vendorBankBoundarySession(t, store, vendorBankTestTenant, "IN", time.Minute, true)
	assertStatusAndCode(t, submit(h, token, resolveCSRF(t, store, token), vendorBankTestVendor, exact), http.StatusForbidden, "ADMIN_OPERATION_FORBIDDEN")
	if policy.phase != "SUBMIT" || policy.submitter.TenantID != vendorBankTestTenant || policy.submitter.Country != "IN" ||
		policy.change.Command.TargetID != vendorBankTestVendor || policy.change.Command.Payload["proposal_id"] != vendorBankTestProposal ||
		len(policy.change.Command.Payload) != 2 || dials.Load() != 0 {
		t.Fatal("well-formed command did not reach live authorization with the exact scoped proposal")
	}
	// Preserve the exact revision beyond the range of integers representable by float64.
	const largeRevision = "9007199254740993"
	large := fmt.Sprintf(`{"proposal_id":%q,"expected_application_revision":%s}`, vendorBankTestProposal, largeRevision)
	assertStatusAndCode(t, submit(h, token, resolveCSRF(t, store, token), vendorBankTestVendor, large), http.StatusForbidden, "ADMIN_OPERATION_FORBIDDEN")
	observed, err := json.Marshal(policy.change.Command.Payload["expected_application_revision"])
	if err != nil || string(observed) != largeRevision || dials.Load() != 0 {
		t.Fatalf("exact revision changed before authorization: %s (%v)", observed, err)
	}

	off, offStore, offPolicy, offDials := vendorBankBoundaryConfig(t, false, nil)
	offHandler, err := NewHandler(off)
	if err != nil {
		t.Fatal(err)
	}
	offToken := vendorBankBoundarySession(t, offStore, vendorBankTestTenant, "IN", time.Minute, true)
	assertStatusAndCode(t, submit(offHandler, offToken, resolveCSRF(t, offStore, offToken), vendorBankTestVendor, exact), http.StatusForbidden, "ADMIN_OPERATION_FORBIDDEN")
	if offDials.Load() != 0 || offPolicy.phase != "" {
		t.Fatal("disabled operation reached policy or persistence")
	}
}
