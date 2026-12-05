package social

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/yazhsab/planext4u-backend/internal/media"
)

type VisualMediaReader interface {
	ResolvePostMedia(Actor, string, string) (media.PrivatePresentation, error)
	ResolveEphemeralMedia(Actor, string) (media.PrivatePresentation, error)
}

func (handler *Handler) resolvePostVisual(writer http.ResponseWriter, request *http.Request) {
	handler.resolveVisualMedia(writer, request, false)
}
func (handler *Handler) resolveEphemeralVisual(writer http.ResponseWriter, request *http.Request) {
	handler.resolveVisualMedia(writer, request, true)
}
func (handler *Handler) resolveVisualMedia(writer http.ResponseWriter, request *http.Request, ephemeral bool) {
	actor, ok := socialActor(writer, request)
	if !ok {
		return
	}
	defer request.Body.Close()
	var input struct{}
	decoder := json.NewDecoder(io.LimitReader(request.Body, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		handler.problem(writer, request, ErrInvalidRequest)
		return
	}
	reader, ok := handler.service.(VisualMediaReader)
	if !ok {
		handler.problem(writer, request, media.ErrDependency)
		return
	}
	var result media.PrivatePresentation
	var err error
	if ephemeral {
		result, err = reader.ResolveEphemeralMedia(actor, request.PathValue("content_id"))
	} else {
		result, err = reader.ResolvePostMedia(actor, request.PathValue("post_id"), request.PathValue("asset_id"))
	}
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writer.Header().Set("Cache-Control", "private, no-store")
	writeSocialJSON(writer, http.StatusOK, result)
}
