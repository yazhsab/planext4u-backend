package localverticals

import "net/http"

type planSessionApplication interface {
	StartPlanSession(Actor, string, PlanRequest) (PlanSession, error)
	CurrentPlanSession(Actor, PlanRequest) (PlanSession, error)
	RefreshPlanSession(Actor, string) (PlanSession, error)
}

func (handler *Handler) registerPlanSessions(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/marketplace/plan-sessions", handler.startPlanSession)
	mux.HandleFunc("GET /v1/marketplace/plan-sessions/current", handler.currentPlanSession)
	mux.HandleFunc("POST /v1/marketplace/plan-sessions/{session_id}/refresh", handler.refreshPlanSession)
}
func (handler *Handler) planActor(writer http.ResponseWriter, request *http.Request) (Actor, planSessionApplication, bool) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return Actor{}, nil, false
	}
	service, ok := handler.service.(planSessionApplication)
	if !ok {
		handler.problem(writer, request, ErrPlanUnavailable)
		return Actor{}, nil, false
	}
	return actor, service, true
}
func (handler *Handler) startPlanSession(writer http.ResponseWriter, request *http.Request) {
	actor, service, ok := handler.planActor(writer, request)
	if !ok {
		return
	}
	var input PlanRequest
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, err := service.StartPlanSession(actor, request.Header.Get("Idempotency-Key"), input)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusCreated, value)
}
func (handler *Handler) currentPlanSession(writer http.ResponseWriter, request *http.Request) {
	actor, service, ok := handler.planActor(writer, request)
	if !ok {
		return
	}
	input := PlanRequest{ListingKind: request.URL.Query().Get("listing_kind"), ListingID: request.URL.Query().Get("listing_id"), Plan: request.URL.Query().Get("plan")}
	value, err := service.CurrentPlanSession(actor, input)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, value)
}
func (handler *Handler) refreshPlanSession(writer http.ResponseWriter, request *http.Request) {
	actor, service, ok := handler.planActor(writer, request)
	if !ok {
		return
	}
	var input struct{}
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, err := service.RefreshPlanSession(actor, request.PathValue("session_id"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, value)
}
