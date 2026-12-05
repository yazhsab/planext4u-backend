package social

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func relayFixtureKey() []byte { return bytes.Repeat([]byte{17}, 32) }
func TestCallCipherProtectsPayloadAndBindsScopeCallSenderAndSequence(t *testing.T) {
	service := &PostgresService{}
	if err := service.SetCallRelayKey([]byte("short")); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal(err)
	}
	if err := service.SetCallRelayKey(relayFixtureKey()); err != nil {
		t.Fatal(err)
	}
	actor := Actor{TenantID: "tenant", Country: "IN"}
	aad := relayAAD(actor, "call-1", "sender-1", "OFFER", 1)
	payload := "v=0\r\na=ice-pwd:private-peer-credential"
	cipher, err := service.callRelay.seal(payload, aad)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(cipher, []byte("private-peer-credential")) {
		t.Fatal("plaintext credential persisted")
	}
	plain, err := service.callRelay.open(cipher, aad)
	if err != nil || plain != payload {
		t.Fatal("relay payload did not round trip")
	}
	for _, other := range [][]byte{relayAAD(Actor{TenantID: "other", Country: "IN"}, "call-1", "sender-1", "OFFER", 1), relayAAD(Actor{TenantID: "tenant", Country: "NG"}, "call-1", "sender-1", "OFFER", 1), relayAAD(actor, "call-2", "sender-1", "OFFER", 1), relayAAD(actor, "call-1", "sender-2", "OFFER", 1), relayAAD(actor, "call-1", "sender-1", "ANSWER", 1), relayAAD(actor, "call-1", "sender-1", "OFFER", 2)} {
		if _, err := service.callRelay.open(cipher, other); !errors.Is(err, ErrCallRelayUnavailable) {
			t.Fatal("ciphertext accepted outside bound context")
		}
	}
	cipher[len(cipher)-1] ^= 1
	if _, err := service.callRelay.open(cipher, aad); !errors.Is(err, ErrCallRelayUnavailable) {
		t.Fatal("tampered ciphertext accepted")
	}
}
func TestCallEndpointsFailClosedWithoutRelayKey(t *testing.T) {
	service := &PostgresService{}
	if _, _, err := service.CreateCall(Actor{}, "unused-key", "unused-conversation", "AUDIO"); !errors.Is(err, ErrCallRelayUnavailable) {
		t.Fatal(err)
	}
	if _, err := service.SignalCall(Actor{}, "unused-call", SignalRequest{Type: "ANSWER", Payload: "opaque"}); !errors.Is(err, ErrCallRelayUnavailable) {
		t.Fatal(err)
	}
	if _, err := service.IncomingCalls(Actor{}); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
}

func TestIncomingCallInboxPublishesDisabledAvailabilityForAuthorizedCustomers(t *testing.T) {
	service := &PostgresService{}
	handler, err := NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	request := func(role string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/social/calls/incoming", nil)
		req.Header.Set("X-Planext4u-Tenant", "11000000-0000-4000-8000-000000000001")
		req.Header.Set("X-Planext4u-Country", "IN")
		req.Header.Set("X-Planext4u-Subject", "21000000-0000-4000-8000-000000000001")
		req.Header.Set("X-Planext4u-Roles", role)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}
	if result := request("RIDER"); result.Code != http.StatusForbidden {
		t.Fatalf("a non-Customer received call availability: %d", result.Code)
	}
	for _, withRelayOnly := range []bool{false, true} {
		if withRelayOnly {
			if err := service.SetCallRelayKey(relayFixtureKey()); err != nil {
				t.Fatal(err)
			}
		}
		res := request("CUSTOMER")
		var page IncomingCallPage
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if res.Code != http.StatusOK || page.CallingAvailable || page.Items == nil || len(page.Items) != 0 ||
			res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("disabled inbox: HTTP %d, %+v", res.Code, page)
		}
	}
}
