package carrier

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
)

const ConsignmentObservationRoute = "POST /internal/carrier/consignment-observations/{authority_id}/{generation_id}"

// ObservationHandler is mounted only on the standalone loopback verifier.
func (s *ConsignmentObservationService) ObservationHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(ConsignmentObservationRoute, s.recordObservation)
	return mux
}

func (s *ConsignmentObservationService) recordObservation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.pool == nil {
		http.NotFound(w, r)
		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	signature := r.Header.Values("X-P4U-Carrier-Signature")
	if err != nil || contentType != "application/json" || len(signature) != 1 {
		http.Error(w, "invalid consignment evidence", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxConsignmentEvidenceSize))
	if err != nil {
		var size *http.MaxBytesError
		if errors.As(err, &size) {
			http.Error(w, "consignment evidence is too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid consignment evidence", http.StatusBadRequest)
		return
	}
	// The exact scope is signed and independently pinned to a vendor key.
	// An administrative decision still checks its own stable maker terms.
	var payload ConsignmentEvidencePayload
	if json.Unmarshal(body, &payload) != nil {
		http.Error(w, "invalid consignment evidence", http.StatusBadRequest)
		return
	}
	observation, err := s.Record(r.Context(), payload.request(), SignedConsignmentEvidence{
		AuthorityID: r.PathValue("authority_id"), GenerationID: r.PathValue("generation_id"), Signature: signature[0], Body: body,
	})
	if err != nil {
		code := http.StatusServiceUnavailable
		switch {
		case errors.Is(err, ErrInvalid):
			code = http.StatusBadRequest
		case errors.Is(err, ErrUnauthorized):
			code = http.StatusUnauthorized
		case errors.Is(err, ErrNotFound):
			code = http.StatusNotFound
		case errors.Is(err, ErrConflict):
			code = http.StatusConflict
		}
		http.Error(w, "consignment observation unavailable", code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if observation.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	_ = json.NewEncoder(w).Encode(struct {
		ID string `json:"observation_id"`
	}{ID: observation.ID})
}
