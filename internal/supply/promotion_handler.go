package supply

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

type promotionWorkflow interface {
	ListPromotions(context.Context, Actor, string, int) (PromotionPage, error)
	GetPromotion(context.Context, Actor, string) (Promotion, error)
	SubmitPromotion(context.Context, Actor, string, string, int64) (Promotion, bool, error)
}

// ParsePromotionPage accepts the same bounded UUID cursor for vendor and admin
// queues. A cursor narrows an already-authorized scope.
func ParsePromotionPage(query string) (string, int, error) {
	values, err := url.ParseQuery(query)
	if err != nil {
		return "", 0, ErrInvalidRequest
	}
	for name, value := range values {
		if (name != "after" && name != "limit") || len(value) != 1 || value[0] == "" {
			return "", 0, ErrInvalidRequest
		}
	}
	limit := 25
	if value := values.Get("limit"); value != "" {
		limit, err = strconv.Atoi(value)
	}
	after := values.Get("after")
	if err != nil || !validPromotionPage(after, limit) {
		return "", 0, ErrInvalidRequest
	}
	return after, limit, nil
}

func (handler *Handler) listPromotions(w http.ResponseWriter, r *http.Request) {
	actor, ok := supplyActor(w, r)
	if !ok {
		return
	}
	workflow, ok := handler.service.(promotionWorkflow)
	if !ok {
		handler.problem(w, r, ErrPromotionAuthorityUnavailable)
		return
	}
	after, limit, err := ParsePromotionPage(r.URL.RawQuery)
	if err != nil {
		handler.problem(w, r, err)
		return
	}
	page, err := workflow.ListPromotions(r.Context(), actor, after, limit)
	if err != nil {
		handler.problem(w, r, err)
		return
	}
	writeSupplyJSON(w, http.StatusOK, page)
}

func (handler *Handler) getPromotion(w http.ResponseWriter, r *http.Request) {
	actor, ok := supplyActor(w, r)
	if !ok {
		return
	}
	workflow, ok := handler.service.(promotionWorkflow)
	if !ok {
		handler.problem(w, r, ErrPromotionAuthorityUnavailable)
		return
	}
	if r.URL.RawQuery != "" {
		handler.problem(w, r, ErrInvalidRequest)
		return
	}
	result, err := workflow.GetPromotion(r.Context(), actor, r.PathValue("promotion_id"))
	if err != nil {
		handler.problem(w, r, err)
		return
	}
	writePromotion(w, http.StatusOK, result, false)
}

func (handler *Handler) submitPromotion(w http.ResponseWriter, r *http.Request) {
	actor, revision, ok := supplyMutation(w, r)
	if !ok {
		return
	}
	workflow, ok := handler.service.(promotionWorkflow)
	if !ok {
		handler.problem(w, r, ErrPromotionAuthorityUnavailable)
		return
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 33))
	body := bytes.TrimSpace(raw)
	if r.URL.RawQuery != "" || err != nil || len(raw) > 32 {
		handler.problem(w, r, ErrInvalidRequest)
		return
	}
	if len(body) != 0 {
		var empty map[string]json.RawMessage
		if json.Unmarshal(body, &empty) != nil || empty == nil || len(empty) != 0 {
			handler.problem(w, r, ErrInvalidRequest)
			return
		}
	}
	result, replay, err := workflow.SubmitPromotion(r.Context(), actor, r.PathValue("promotion_id"), r.Header.Get("Idempotency-Key"), revision)
	if err != nil {
		handler.problem(w, r, err)
		return
	}
	writePromotion(w, http.StatusOK, result, replay)
}

func writePromotion(w http.ResponseWriter, status int, result Promotion, replay bool) {
	if result.Revision > 0 {
		w.Header().Set("ETag", fmt.Sprintf(`"%d"`, result.Revision))
	}
	writeSupplyReplay(w, status, result, replay)
}
