package social

import (
	"context"
	"net/http"
	"strconv"
)

type CreatorTelemetryApplication interface {
	StartQualifiedView(context.Context, Actor, string, string, string) (QualifiedViewSession, bool, error)
	PulseQualifiedView(context.Context, Actor, string, string, ViewPulse) (ViewPulseResult, error)
	CreatorEligibility(context.Context, Actor) (CreatorEligibility, error)
	EnrollCreatorRewards(context.Context, Actor, string, int64, bool) (CreatorEnrollment, bool, error)
	CreatorRewardHistory(context.Context, Actor, string, int) (CreatorRewardPage, error)
	ContentTelemetry(context.Context, Actor, string, string) (ContentTelemetry, error)
}

func (h *Handler) registerCreatorTelemetry(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/social/ephemeral/{content_id}/interactions", h.ephemeralInteraction)
	mux.HandleFunc("POST /v1/social/telemetry/views", h.startQualifiedView)
	mux.HandleFunc("POST /v1/social/telemetry/views/{session_id}/pulses", h.pulseQualifiedView)
	mux.HandleFunc("GET /v1/social/creator-rewards/eligibility", h.creatorEligibility)
	mux.HandleFunc("PUT /v1/social/creator-rewards/enrollment", h.enrollCreator)
	mux.HandleFunc("GET /v1/social/creator-rewards", h.creatorHistory)
	mux.HandleFunc("GET /v1/social/telemetry/content/{source_kind}/{source_id}", h.contentTelemetry)
}
func (h *Handler) telemetryApplication(w http.ResponseWriter, r *http.Request) (CreatorTelemetryApplication, Actor, bool) {
	a, ok := socialActor(w, r)
	if !ok {
		return nil, a, false
	}
	s, ok := h.service.(CreatorTelemetryApplication)
	if !ok {
		h.problem(w, r, ErrRewardsUnavailable)
		return nil, a, false
	}
	return s, a, true
}
func (h *Handler) startQualifiedView(w http.ResponseWriter, r *http.Request) {
	s, a, ok := h.telemetryApplication(w, r)
	if !ok {
		return
	}
	var in struct {
		SourceKind string `json:"source_kind"`
		SourceID   string `json:"source_id"`
	}
	if !decodeSocialJSON(w, r, &in) {
		return
	}
	out, replay, e := s.StartQualifiedView(r.Context(), a, r.Header.Get("Idempotency-Key"), in.SourceKind, in.SourceID)
	if e != nil {
		h.problem(w, r, e)
		return
	}
	writeSocialReplay(w, http.StatusCreated, out, replay)
}
func (h *Handler) pulseQualifiedView(w http.ResponseWriter, r *http.Request) {
	s, a, ok := h.telemetryApplication(w, r)
	if !ok {
		return
	}
	var in ViewPulse
	if !decodeSocialJSON(w, r, &in) {
		return
	}
	out, e := s.PulseQualifiedView(r.Context(), a, r.Header.Get("Idempotency-Key"), r.PathValue("session_id"), in)
	if e != nil {
		h.problem(w, r, e)
		return
	}
	writeSocialReplay(w, http.StatusOK, out, out.Replayed)
}
func (h *Handler) creatorEligibility(w http.ResponseWriter, r *http.Request) {
	s, a, ok := h.telemetryApplication(w, r)
	if !ok {
		return
	}
	out, e := s.CreatorEligibility(r.Context(), a)
	if e != nil {
		h.problem(w, r, e)
		return
	}
	writeSocialJSON(w, http.StatusOK, out)
}
func (h *Handler) enrollCreator(w http.ResponseWriter, r *http.Request) {
	s, a, ok := h.telemetryApplication(w, r)
	if !ok {
		return
	}
	var in struct {
		ExpectedRevision int64 `json:"expected_revision"`
		Enrolled         bool  `json:"enrolled"`
	}
	if !decodeSocialJSON(w, r, &in) {
		return
	}
	out, replay, e := s.EnrollCreatorRewards(r.Context(), a, r.Header.Get("Idempotency-Key"), in.ExpectedRevision, in.Enrolled)
	if e != nil {
		h.problem(w, r, e)
		return
	}
	writeSocialReplay(w, http.StatusOK, out, replay)
}
func (h *Handler) creatorHistory(w http.ResponseWriter, r *http.Request) {
	s, a, ok := h.telemetryApplication(w, r)
	if !ok {
		return
	}
	limit := 0
	var e error
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, e = strconv.Atoi(raw)
		if e != nil {
			h.problem(w, r, ErrInvalidRequest)
			return
		}
	}
	out, e := s.CreatorRewardHistory(r.Context(), a, r.URL.Query().Get("cursor"), limit)
	if e != nil {
		h.problem(w, r, e)
		return
	}
	writeSocialJSON(w, http.StatusOK, out)
}
func (h *Handler) contentTelemetry(w http.ResponseWriter, r *http.Request) {
	s, a, ok := h.telemetryApplication(w, r)
	if !ok {
		return
	}
	out, e := s.ContentTelemetry(r.Context(), a, r.PathValue("source_kind"), r.PathValue("source_id"))
	if e != nil {
		h.problem(w, r, e)
		return
	}
	writeSocialJSON(w, http.StatusOK, out)
}

func (h *Handler) ephemeralInteraction(w http.ResponseWriter, r *http.Request) {
	a, ok := socialActor(w, r)
	if !ok {
		return
	}
	s, ok := h.service.(interface {
		RecordEphemeralInteraction(context.Context, Actor, string, string, EphemeralInteractionRequest) (EphemeralInteraction, bool, error)
	})
	if !ok {
		h.problem(w, r, ErrRewardsUnavailable)
		return
	}
	var in EphemeralInteractionRequest
	if !decodeSocialJSON(w, r, &in) {
		return
	}
	out, replay, e := s.RecordEphemeralInteraction(r.Context(), a, r.Header.Get("Idempotency-Key"), r.PathValue("content_id"), in)
	if e != nil {
		h.problem(w, r, e)
		return
	}
	writeSocialReplay(w, http.StatusCreated, out, replay)
}
