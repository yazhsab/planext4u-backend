package bankverification

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type eligibilityFixture struct {
	eligible bool
	err      error
	last     Scope
}

func (f *eligibilityFixture) EligibleFranchiseHolder(_ context.Context, s Scope) (bool, error) {
	f.last = s
	return f.eligible, f.err
}

func TestFranchiseDestinationRequiresCurrentLicenceAndBoundProviderToken(t *testing.T) {
	_, provider, repository, now := bankFixture(t)
	eligibility := &eligibilityFixture{eligible: true}
	service, _ := NewServiceWithFranchiseEligibility(repository, provider, eligibility, func() time.Time { return *now })
	scope := bankScope()
	scope.Role = "FRANCHISE"
	pending, err := service.Start(t.Context(), scope, "franchise-bank-key-001", "Licensed Holder")
	if err != nil || pending.Status != "PENDING" || eligibility.last != scope {
		t.Fatalf("start: %+v %v", pending, err)
	}
	provider.status = "VERIFIED"
	if _, err = service.Refresh(t.Context(), scope, pending.ID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing destination token accepted: %v", err)
	}
	provider.mu.Lock()
	result := provider.values[pending.ID]
	result.DestinationReference = "beneficiary-verified-0001"
	provider.values[pending.ID] = result
	provider.mu.Unlock()
	verified, err := service.Refresh(t.Context(), scope, pending.ID)
	if err != nil || verified.Status != "VERIFIED" || verified.Account == nil {
		t.Fatalf("verified: %+v %v", verified, err)
	}
	raw, _ := json.Marshal(verified)
	if strings.Contains(string(raw), result.DestinationReference) || strings.Contains(string(raw), "destination_reference") {
		t.Fatal("private beneficiary token exposed")
	}
	record, err := repository.Get(t.Context(), scope, pending.ID)
	if err != nil || record.DestinationReference != result.DestinationReference {
		t.Fatalf("destination not persisted: %+v %v", record, err)
	}
	provider.mu.Lock()
	result.DestinationReference = "beneficiary-different-0002"
	provider.values[pending.ID] = result
	provider.mu.Unlock()
	if _, err = service.Refresh(t.Context(), scope, pending.ID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("silent destination replacement accepted: %v", err)
	}
	eligibility.eligible = false
	if _, err = service.Current(t.Context(), scope); !errors.Is(err, ErrForbidden) {
		t.Fatal("revoked holder read", err)
	}
	if _, err = service.Resolve(t.Context(), scope, verified.Account.Reference, "Licensed Holder"); !errors.Is(err, ErrForbidden) {
		t.Fatal("revoked holder resolve", err)
	}
	legacy, _ := NewService(repository, provider, func() time.Time { return *now })
	if _, err = legacy.Start(t.Context(), scope, "franchise-bank-key-002", "Licensed Holder"); !errors.Is(err, ErrForbidden) {
		t.Fatal("missing eligibility authority", err)
	}
	eligibility.err = errors.New("database unavailable")
	if _, err = service.Start(t.Context(), scope, "franchise-bank-key-003", "Licensed Holder"); !errors.Is(err, ErrUnavailable) {
		t.Fatal("eligibility outage", err)
	}
}

func TestFranchiseBankHTTPBindsCustomerToLicenceAndRejectsClientDestination(t *testing.T) {
	_, provider, repository, now := bankFixture(t)
	eligibility := &eligibilityFixture{}
	service, _ := NewServiceWithFranchiseEligibility(repository, provider, eligibility, func() time.Time { return *now })
	handler, _ := NewHandler(service)
	send := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Planext4u-Tenant", bankScope().TenantID)
		r.Header.Set("X-Planext4u-Country", "IN")
		r.Header.Set("X-Planext4u-Subject", bankScope().Subject)
		r.Header.Set("X-Planext4u-Roles", "CUSTOMER")
		r.Header.Set("Idempotency-Key", "franchise-bank-http-001")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if w := send("GET", "/v1/franchise/eligibility", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"eligible":false`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := send("POST", "/v1/franchise/bank-verifications", `{"holder_name":"Licensed Holder"}`); w.Code != http.StatusForbidden {
		t.Fatal(w.Code)
	}
	eligibility.eligible = true
	if w := send("POST", "/v1/franchise/bank-verifications", `{"holder_name":"Licensed Holder","destination_reference":"untrusted-account"}`); w.Code != 422 {
		t.Fatal(w.Code)
	}
	if w := send("POST", "/v1/franchise/bank-verifications", `{"holder_name":"Licensed Holder"}`); w.Code != 201 || eligibility.last.Role != "FRANCHISE" || eligibility.last.Subject != bankScope().Subject {
		t.Fatal(w.Code, w.Body.String())
	}
}
