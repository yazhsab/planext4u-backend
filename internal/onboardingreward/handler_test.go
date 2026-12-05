package onboardingreward

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestHandlerRejectsClientRewardAuthorityAndUsesPrivateFreeErrorEnvelope(t *testing.T) {
	if _, e := NewHandler(nil); e == nil {
		t.Fatal("nil service accepted")
	}
	h, _ := NewHandler(&Service{})
	for _, body := range []string{`null`, `[]`, `{"points":100}`, `{"device_hash":"forged"}`, `{"completed":true}`, `{} {}`, strings.Repeat("x", 1025)} {
		r := httptest.NewRequest(http.MethodPost, "/v1/me/onboarding-rewards", strings.NewReader(body))
		r.Header.Set("X-Planext4u-Tenant", uuid.NewString())
		r.Header.Set("X-Planext4u-Country", "IN")
		r.Header.Set("X-Planext4u-Subject", uuid.NewString())
		r.Header.Set("X-Planext4u-Session", uuid.NewString())
		r.Header.Set("X-Correlation-ID", "synthetic-correlation")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Fatal(body, w.Code, w.Body.String())
		}
		var v struct {
			Error struct {
				Code, Message string
				CorrelationID string `json:"correlation_id"`
				Retryable     bool
			}
		}
		if json.Unmarshal(w.Body.Bytes(), &v) != nil || v.Error.Code != "ONBOARDING_REWARD_INVALID" || v.Error.CorrelationID != "synthetic-correlation" {
			t.Fatal(w.Body.String())
		}
		for key, want := range map[string]string{"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer"} {
			if w.Header().Get(key) != want {
				t.Fatal(key, w.Header())
			}
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/me/onboarding-rewards", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("missing identity context accepted", w.Code)
	}
}
