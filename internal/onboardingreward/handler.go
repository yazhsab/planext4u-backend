package onboardingreward

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/yazhsab/planext4u-backend/internal/identity"
)

// NewHandler expects gateway-authenticated identity headers. The service still
// verifies the exact live scoped session and CUSTOMER authority on every call.
func NewHandler(s *Service) (http.Handler, error) {
	if s == nil {
		return nil, ErrInvalid
	}
	mux := http.NewServeMux()
	handle := func(kind string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "no-referrer")
			trusted := identity.TrustedIdentity{TenantID: r.Header.Get("X-Planext4u-Tenant"), Country: r.Header.Get("X-Planext4u-Country"), Subject: r.Header.Get("X-Planext4u-Subject"), Session: r.Header.Get("X-Planext4u-Session")}
			if _, e := scopeFor(trusted); e != nil {
				writeRewardError(w, r, e)
				return
			}
			if r.Method == http.MethodPost && r.Body != nil {
				raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
				if err != nil {
					writeRewardError(w, r, ErrInvalid)
					return
				}
				raw = bytes.TrimSpace(raw)
				if len(raw) > 0 && !bytes.Equal(raw, []byte("{}")) {
					// Whitespace inside an empty object is valid, but null/arrays/fields are not.
					var object map[string]json.RawMessage
					if raw[0] != '{' || json.Unmarshal(raw, &object) != nil || object == nil || len(object) != 0 {
						writeRewardError(w, r, ErrInvalid)
						return
					}
				}
			}
			var result any
			var e error
			switch kind {
			case Registration:
				result, e = s.Register(r.Context(), trusted)
			case Onboarding:
				result, e = s.CompleteOnboarding(r.Context(), trusted)
			default:
				result, e = s.Status(r.Context(), trusted)
			}
			if e != nil && !errors.Is(e, ErrPending) {
				writeRewardError(w, r, e)
				return
			}
			if errors.Is(e, ErrPending) {
				w.WriteHeader(http.StatusAccepted)
			}
			_ = json.NewEncoder(w).Encode(result)
		}
	}
	mux.HandleFunc("POST /v1/me/registration-rewards", handle(Registration))
	mux.HandleFunc("POST /v1/me/onboarding-rewards", handle(Onboarding))
	mux.HandleFunc("GET /v1/me/onboarding-rewards", handle("STATUS"))
	return mux, nil
}
func writeRewardError(w http.ResponseWriter, r *http.Request, e error) {
	status, code := http.StatusServiceUnavailable, "ONBOARDING_REWARD_UNAVAILABLE"
	switch {
	case errors.Is(e, ErrInvalid):
		status, code = http.StatusBadRequest, "ONBOARDING_REWARD_INVALID"
	case errors.Is(e, ErrForbidden):
		status, code = http.StatusForbidden, "ONBOARDING_REWARD_FORBIDDEN"
	case errors.Is(e, ErrIneligible):
		status, code = http.StatusConflict, "ONBOARDING_REWARD_NOT_ELIGIBLE"
	case errors.Is(e, ErrConflict):
		status, code = http.StatusConflict, "ONBOARDING_REWARD_CONFLICT"
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": "Registration reward could not be confirmed. Please try again later.", "correlation_id": r.Header.Get("X-Correlation-ID"), "retryable": status == http.StatusServiceUnavailable, "field_errors": []any{}, "details": map[string]any{}}})
}
