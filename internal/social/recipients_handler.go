package social

import (
	"net/http"
	"strconv"
)

func (h *Handler) registerRecipientDiscovery(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/social/message-recipients", h.searchRecipients)
	mux.HandleFunc("GET /v1/social/profiles/{profile_id}/messaging-entry", h.messagingEntry)
}
func (h *Handler) searchRecipients(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	actor, ok := socialActor(w, r)
	if !ok {
		return
	}
	service, ok := h.service.(RecipientDiscovery)
	if !ok {
		h.problem(w, r, ErrRecipientDiscoveryUnavailable)
		return
	}
	query := r.URL.Query()
	for key, values := range query {
		if (key != "q" && key != "cursor" && key != "limit") || len(values) != 1 {
			h.problem(w, r, ErrInvalidRequest)
			return
		}
	}
	limit := 0
	if raw := query.Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil {
			h.problem(w, r, ErrInvalidRequest)
			return
		}
	}
	value, err := service.SearchRecipients(actor, RecipientSearchRequest{Query: query.Get("q"), Cursor: query.Get("cursor"), Limit: limit})
	if err != nil {
		h.problem(w, r, err)
		return
	}
	writeSocialJSON(w, http.StatusOK, value)
}
func (h *Handler) messagingEntry(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	actor, ok := socialActor(w, r)
	if !ok {
		return
	}
	service, ok := h.service.(RecipientDiscovery)
	if !ok {
		h.problem(w, r, ErrRecipientDiscoveryUnavailable)
		return
	}
	value, err := service.MessagingEntry(actor, r.PathValue("profile_id"))
	if err != nil {
		h.problem(w, r, err)
		return
	}
	writeSocialJSON(w, http.StatusOK, value)
}
