package localverticals

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"net/http"
	"strconv"
)

type classifiedGeographyProvider interface {
	ClassifiedGeographyOptions(context.Context, Actor, string, string, string, int) (classifiedgeo.OptionPage, error)
}

func (h *Handler) classifiedGeography(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFrom(w, r)
	if !ok {
		return
	}
	provider, ok := h.service.(classifiedGeographyProvider)
	if !ok {
		h.problem(w, r, ErrGeographyUnavailable)
		return
	}
	limit, err := parseLimit(r.URL.Query().Get("limit"))
	if err != nil {
		h.problem(w, r, ErrInvalidRequest)
		return
	}
	q := r.URL.Query()
	page, err := provider.ClassifiedGeographyOptions(r.Context(), actor, q.Get("kind"), q.Get("parent_id"), q.Get("cursor"), limit)
	if errors.Is(err, classifiedgeo.ErrInvalid) {
		err = ErrInvalidRequest
	}
	if err != nil {
		h.problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}
func classifiedInteger(r *http.Request, key string) (int64, error) {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, ErrInvalidRequest
	}
	return v, nil
}
