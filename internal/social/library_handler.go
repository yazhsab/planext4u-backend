package social

import (
	"net/http"
	"strconv"
)

func libraryLimit(request *http.Request) (int, error) {
	raw := request.URL.Query().Get("limit")
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 50 {
		return 0, ErrInvalidRequest
	}
	return n, nil
}
func (handler *Handler) collections(writer http.ResponseWriter, request *http.Request) {
	actor, ok := socialActor(writer, request)
	if !ok {
		return
	}
	limit, err := libraryLimit(request)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	page, err := handler.service.Collections(actor, request.URL.Query().Get("cursor"), limit)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writer.Header().Set("Cache-Control", "private, no-store")
	writeSocialJSON(writer, http.StatusOK, page)
}
func (handler *Handler) collectionContent(writer http.ResponseWriter, request *http.Request) {
	actor, ok := socialActor(writer, request)
	if !ok {
		return
	}
	limit, err := libraryLimit(request)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	page, err := handler.service.CollectionContent(actor, request.PathValue("collection_id"), request.URL.Query().Get("cursor"), limit)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writer.Header().Set("Cache-Control", "private, no-store")
	writeSocialJSON(writer, http.StatusOK, page)
}
func (handler *Handler) followRequests(writer http.ResponseWriter, request *http.Request) {
	actor, ok := socialActor(writer, request)
	if !ok {
		return
	}
	limit, err := libraryLimit(request)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	page, err := handler.service.FollowRequests(actor, request.URL.Query().Get("cursor"), limit)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writer.Header().Set("Cache-Control", "private, no-store")
	writeSocialJSON(writer, http.StatusOK, page)
}
