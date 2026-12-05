package social

import "net/http"

type callRelayReader interface {
	Call(Actor, string) (CallSession, error)
	IncomingCalls(Actor) (IncomingCallPage, error)
	CallSignals(Actor, string, string) (CallSignalPage, error)
}

func (handler *Handler) incomingCalls(writer http.ResponseWriter, request *http.Request) {
	actor, ok := socialActor(writer, request)
	if !ok {
		return
	}
	reader, ok := handler.service.(callRelayReader)
	if !ok {
		handler.problem(writer, request, ErrCallRelayUnavailable)
		return
	}
	page, err := reader.IncomingCalls(actor)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeSocialJSON(writer, http.StatusOK, page)
}
func (handler *Handler) getCall(writer http.ResponseWriter, request *http.Request) {
	actor, ok := socialActor(writer, request)
	if !ok {
		return
	}
	reader, ok := handler.service.(callRelayReader)
	if !ok {
		handler.problem(writer, request, ErrCallRelayUnavailable)
		return
	}
	value, err := reader.Call(actor, request.PathValue("call_id"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeSocialJSON(writer, http.StatusOK, value)
}
func (handler *Handler) callSignals(writer http.ResponseWriter, request *http.Request) {
	actor, ok := socialActor(writer, request)
	if !ok {
		return
	}
	reader, ok := handler.service.(callRelayReader)
	if !ok {
		handler.problem(writer, request, ErrCallRelayUnavailable)
		return
	}
	page, err := reader.CallSignals(actor, request.PathValue("call_id"), request.URL.Query().Get("after"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeSocialJSON(writer, http.StatusOK, page)
}
