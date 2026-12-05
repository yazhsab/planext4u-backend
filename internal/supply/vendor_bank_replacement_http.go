package supply

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

func VendorBankReplacementEnabled(lookup func(string) (string, bool)) (bool, error) {
	raw, present := lookup("VENDOR_BANK_REPLACEMENT_ENABLED")
	if !present {
		return false, nil
	}
	return strconv.ParseBool(strings.TrimSpace(raw))
}

// A nil service represents a disabled rollout. Keep its API response shaped
// like other Supply errors so clients can distinguish it from an outage.
func NewVendorBankReplacementHandler(service *VendorBankReplacementService) http.Handler {
	mux := http.NewServeMux()
	handle := func(run func(http.ResponseWriter, *http.Request, VendorBankReplacementScope) (VendorBankReplacementProposal, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			actor, ok := supplyActor(w, r)
			if !ok {
				return
			}
			vendor := false
			for _, role := range actor.Roles {
				if strings.EqualFold(strings.TrimSpace(role), "VENDOR") {
					vendor = true
				}
			}
			if !vendor || actor.Country != "IN" {
				writeSupplyProblem(w, r, http.StatusForbidden, "VENDOR_BANK_REPLACEMENT_FORBIDDEN", "This vendor cannot change a payout destination in the current country.")
				return
			}
			if r.URL.RawQuery != "" {
				writeSupplyProblem(w, r, http.StatusUnprocessableEntity, "VENDOR_BANK_REPLACEMENT_INVALID", "Check the bank replacement request.")
				return
			}
			if service == nil {
				writeSupplyProblem(w, r, http.StatusNotFound, "VENDOR_BANK_REPLACEMENT_DISABLED", "Payout bank changes are unavailable.")
				return
			}
			value, err := run(w, r, VendorBankReplacementScope{TenantID: actor.TenantID, Country: actor.Country, VendorID: actor.Subject})
			switch {
			case err == nil:
				writeSupplyReplay(w, http.StatusOK, value, false)
			case errors.Is(err, errInvalidBankReplacementBody):
				// The strict decoder wrote the problem response.
			case errors.Is(err, ErrNotFound):
				writeSupplyProblem(w, r, http.StatusNotFound, "VENDOR_BANK_REPLACEMENT_NOT_FOUND", "No bank replacement proposal was found.")
			case errors.Is(err, ErrConflict):
				writeSupplyProblem(w, r, http.StatusConflict, "VENDOR_BANK_REPLACEMENT_CONFLICT", "Check the current application and proposal before continuing.")
			case errors.Is(err, ErrVendorBankReplacementEvidence):
				writeSupplyProblem(w, r, http.StatusConflict, "VENDOR_BANK_REPLACEMENT_REFRESH_REQUIRED", "Refresh this hosted verification before submitting.")
			case errors.Is(err, ErrForbidden):
				writeSupplyProblem(w, r, http.StatusForbidden, "VENDOR_BANK_REPLACEMENT_FORBIDDEN", "This vendor cannot manage the proposal.")
			case errors.Is(err, ErrInvalidRequest):
				writeSupplyProblem(w, r, http.StatusUnprocessableEntity, "VENDOR_BANK_REPLACEMENT_INVALID", "Check the bank replacement request.")
			default:
				writeSupplyProblem(w, r, http.StatusServiceUnavailable, "VENDOR_BANK_REPLACEMENT_UNAVAILABLE", "The proposal status could not be confirmed. Check it before trying again.")
			}
		}
	}
	mux.HandleFunc("GET /v1/vendor/bank-replacement-requests/current", handle(func(_ http.ResponseWriter, r *http.Request, scope VendorBankReplacementScope) (VendorBankReplacementProposal, error) {
		return service.Current(r.Context(), scope)
	}))
	mux.HandleFunc("POST /v1/vendor/bank-replacement-requests", handle(func(w http.ResponseWriter, r *http.Request, scope VendorBankReplacementScope) (VendorBankReplacementProposal, error) {
		var input VendorBankReplacementInput
		if !decodeSupplyJSON(w, r, &input) {
			return VendorBankReplacementProposal{}, errInvalidBankReplacementBody
		}
		return service.Submit(r.Context(), scope, r.Header.Get("Idempotency-Key"), input)
	}))
	mux.HandleFunc("POST /v1/vendor/bank-replacement-requests/{request_id}/cancel", handle(func(w http.ResponseWriter, r *http.Request, scope VendorBankReplacementScope) (VendorBankReplacementProposal, error) {
		if !validKey(r.Header.Get("Idempotency-Key")) {
			return VendorBankReplacementProposal{}, ErrInvalidRequest
		}
		var input map[string]json.RawMessage
		if !decodeSupplyJSON(w, r, &input) {
			return VendorBankReplacementProposal{}, errInvalidBankReplacementBody
		}
		if input == nil || len(input) != 0 {
			return VendorBankReplacementProposal{}, ErrInvalidRequest
		}
		return service.Cancel(r.Context(), scope, r.PathValue("request_id"))
	}))
	return mux
}

var errInvalidBankReplacementBody = errors.New("invalid bank replacement body")
