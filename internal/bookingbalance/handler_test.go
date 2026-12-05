package bookingbalance

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type handlerFake struct {
	calls int
	scope Scope
	input Request
	err   error
}

func (f *handlerFake) Get(_ context.Context, s Scope, id string) (View, error) {
	f.calls++
	f.scope = s
	return View{BookingID: id, State: "AVAILABLE", AllowedMethods: []payment.Method{}}, f.err
}
func (f *handlerFake) Collect(_ context.Context, s Scope, _ string, id string, r Request) (View, bool, error) {
	f.calls++
	f.scope = s
	f.input = r
	return View{BookingID: id, IntentID: "33333333-3333-4333-8333-333333333333", State: "AUTHORIZED", AllowedMethods: []payment.Method{}}, false, f.err
}
func TestBalanceHTTPRequiresCustomerAndRejectsClientAmounts(t *testing.T) {
	f := &handlerFake{}
	h, _ := NewHandler(f)
	send := func(method, body, roles string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/v1/service-bookings/22222222-2222-4222-8222-222222222222/balance", bytes.NewBufferString(body))
		r.Header.Set("X-Planext4u-Tenant", "11111111-1111-4111-8111-111111111111")
		r.Header.Set("X-Planext4u-Subject", "44444444-4444-4444-8444-444444444444")
		r.Header.Set("X-Planext4u-Country", "IN")
		r.Header.Set("X-Planext4u-Roles", roles)
		r.Header.Set("Idempotency-Key", "customer-balance-request-001")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := send(http.MethodGet, "", "VENDOR"); w.Code != http.StatusForbidden {
		t.Fatal(w.Code)
	}
	if w := send(http.MethodPost, `{"expected_revision":1,"payment_method":"RAZORPAY","amount_minor":1}`, "CUSTOMER"); w.Code != http.StatusUnprocessableEntity {
		t.Fatal(w.Code)
	}
	if f.calls != 0 {
		t.Fatal("unauthorized input reached money authority")
	}
	if w := send(http.MethodPost, `{"expected_revision":1,"payment_method":"RAZORPAY"}`+strings.Repeat(" ", 8192)+`{}`, "CUSTOMER"); w.Code != http.StatusUnprocessableEntity || f.calls != 0 {
		t.Fatal("oversized/trailing balance request accepted", w.Code)
	}
	if w := send(http.MethodPost, `{"expected_revision":1,"payment_method":"RAZORPAY"}`, "CUSTOMER"); w.Code != http.StatusCreated || f.input.ExpectedRevision != 1 || f.scope.Country != "IN" {
		t.Fatal(w.Code, f.input)
	}
	f.err = ErrPending
	if w := send(http.MethodPost, `{"expected_revision":1,"payment_method":"RAZORPAY"}`, "CUSTOMER"); w.Code != http.StatusAccepted {
		t.Fatal(w.Code)
	}
	for _, err := range []error{ErrInvalid, ErrNotFound, ErrConflict, ErrIncomplete, ErrPending} {
		f.err = err
		w := send(http.MethodGet, "", "CUSTOMER")
		if w.Code < 400 {
			t.Fatal("failure exposed success", err)
		}
	}
}

func TestBalanceConsentValidationAndStateClassification(t *testing.T) {
	if validScope(Scope{}) || validKey("short") || eligible("DISPUTED") || eligible("CANCELLED") {
		t.Fatal("invalid consent state accepted")
	}
	if !eligible("COMPLETED") || !review("DISPUTED") || !cancellation("CANCEL_REQUESTED") || captured(payment.StatusRefundSubmitted) {
		t.Fatal("financial state classification changed")
	}
	if _, err := NewService(nil, nil, nil); err != ErrInvalid {
		t.Fatal(err)
	}
	if _, err := NewHandler(nil); err != ErrInvalid {
		t.Fatal(err)
	}
}
