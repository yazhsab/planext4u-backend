package walletcash

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type handlerFake struct {
	calls  int
	scope  Scope
	input  TopupRequest
	err    error
	replay bool
}

func (f *handlerFake) Account(_ context.Context, s Scope) (Account, error) {
	f.calls++
	f.scope = s
	return Account{Currency: "INR", Entries: []Entry{}}, f.err
}
func (f *handlerFake) ListTopups(_ context.Context, s Scope) ([]Topup, error) {
	f.calls++
	f.scope = s
	return []Topup{}, f.err
}
func (f *handlerFake) GetTopup(_ context.Context, s Scope, id string) (Topup, error) {
	f.calls++
	f.scope = s
	return Topup{ID: id, State: "PAYMENT_PENDING"}, f.err
}
func (f *handlerFake) CreateTopup(_ context.Context, s Scope, _ string, r TopupRequest) (Topup, bool, error) {
	f.calls++
	f.scope = s
	f.input = r
	return Topup{ID: "33333333-3333-4333-8333-333333333333", State: "AUTHORIZED"}, f.replay, f.err
}

func TestCashWalletHTTPRequiresCustomerAndExactConsent(t *testing.T) {
	f := &handlerFake{}
	h, _ := NewHandler(f)
	send := func(method, path, body, roles string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		r.Header.Set("X-Planext4u-Tenant", "11111111-1111-4111-8111-111111111111")
		r.Header.Set("X-Planext4u-Subject", "44444444-4444-4444-8444-444444444444")
		r.Header.Set("X-Planext4u-Country", "IN")
		r.Header.Set("X-Planext4u-Roles", roles)
		r.Header.Set("Idempotency-Key", "customer-cash-topup-authorization")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := send(http.MethodGet, "/v1/wallet/cash", "", "VENDOR"); w.Code != http.StatusForbidden {
		t.Fatal(w.Code)
	}
	for _, body := range []string{`{"amount_minor":10000,"currency":"INR","payment_method":"RAZORPAY","customer_id":"sibling"}`, `{"amount_minor":10000,"currency":"INR","payment_method":"RAZORPAY"}` + strings.Repeat(" ", 8192) + `{}`} {
		if w := send(http.MethodPost, "/v1/wallet/cash/topups", body, "CUSTOMER"); w.Code != http.StatusUnprocessableEntity {
			t.Fatal(w.Code)
		}
	}
	if f.calls != 0 {
		t.Fatal("untrusted input reached money authority")
	}
	body := `{"amount_minor":10000,"currency":"INR","payment_method":"RAZORPAY"}`
	if w := send(http.MethodPost, "/v1/wallet/cash/topups", body, "CUSTOMER"); w.Code != http.StatusCreated || f.input.AmountMinor != 10000 || f.scope.Country != "IN" {
		t.Fatal(w.Code, f.input)
	}
	f.replay = true
	if w := send(http.MethodPost, "/v1/wallet/cash/topups", body, "CUSTOMER"); w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal(w.Code)
	}
	f.err = ErrPending
	if w := send(http.MethodPost, "/v1/wallet/cash/topups", body, "CUSTOMER"); w.Code != http.StatusAccepted {
		t.Fatal(w.Code)
	}
	for _, err := range []error{ErrInvalid, ErrNotFound, ErrConflict, ErrReview, ErrPending} {
		f.err = err
		if w := send(http.MethodGet, "/v1/wallet/cash", "", "CUSTOMER"); w.Code < 400 {
			t.Fatal("financial failure exposed success", err)
		}
	}
}
