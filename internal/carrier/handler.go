package carrier

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
)

// CallbackHandler is an unmounted bridge ingress. A runtime must separately
// configure its dedicated ingress and trusted custody verifier before mounting.
func (s *Service) CallbackHandler() http.Handler {
	return callbackHandler(s.enabled, s.ApplyCallback)
}

// CallbackHandler exposes the owner-scoped ingress for all lifecycle stages.
func (a *DeliveryAttester) CallbackHandler() http.Handler {
	return callbackHandler(a.pool != nil, a.RecordCallback)
}

func callbackHandler(enabled bool, apply func(context.Context, SignedCallback) (Status, error)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/carrier/callbacks/{authority_id}/{generation_id}", func(w http.ResponseWriter, r *http.Request) {
		writeCallback(w, r, enabled, apply)
	})
	return mux
}

func writeCallback(w http.ResponseWriter, r *http.Request, enabled bool, apply func(context.Context, SignedCallback) (Status, error)) {
	w.Header().Set("Cache-Control", "no-store")
	if !enabled {
		http.NotFound(w, r)
		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	issued, signature := r.Header.Values("X-P4U-Carrier-Issued-At"), r.Header.Values("X-P4U-Carrier-Signature")
	if err != nil || contentType != "application/json" || len(issued) != 1 || len(signature) != 1 {
		http.Error(w, "invalid carrier callback", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCallbackBytes))
	if err != nil {
		var size *http.MaxBytesError
		if errors.As(err, &size) {
			http.Error(w, "carrier callback is too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid carrier callback", http.StatusBadRequest)
		return
	}
	status, err := apply(r.Context(), SignedCallback{
		AuthorityID: r.PathValue("authority_id"), GenerationID: r.PathValue("generation_id"),
		IssuedAt: issued[0], Signature: signature[0], Body: body,
	})
	if err != nil {
		code := http.StatusServiceUnavailable
		switch err {
		case ErrInvalid:
			code = http.StatusBadRequest
		case ErrUnauthorized:
			code = http.StatusUnauthorized
		case ErrNotFound:
			code = http.StatusNotFound
		case ErrConflict:
			code = http.StatusConflict
		}
		http.Error(w, "carrier callback could not be recorded", code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}
