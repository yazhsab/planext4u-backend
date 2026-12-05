package social

import "net/http"

func (handler *Handler) callICEConfig(writer http.ResponseWriter, request *http.Request) {
	actor, ok := socialActor(writer, request)
	if !ok {
		return
	}
	provider, ok := handler.service.(interface {
		CallICEConfig(Actor, string) (CallICEConfig, error)
	})
	if !ok {
		handler.problem(writer, request, ErrCallRelayUnavailable)
		return
	}
	result, err := provider.CallICEConfig(actor, request.PathValue("call_id"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeSocialJSON(writer, http.StatusOK, result)
}
