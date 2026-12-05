package localverticals

import (
	"github.com/yazhsab/planext4u-backend/internal/media"
	"net/http"
	"strings"
)

type MarketplaceWorkflows interface {
	OwnedHomes(Actor, ActivityFilter) (HomePage, error)
	OwnedClassifieds(Actor, ActivityFilter) (ClassifiedPage, error)
	Inquiries(Actor, ActivityFilter) (InquiryPage, error)
	Visits(Actor, ActivityFilter) (VisitPage, error)
	TransitionInquiry(Actor, string, string, int64, ActivityTransition) (Inquiry, bool, error)
	TransitionVisit(Actor, string, string, int64, ActivityTransition) (Visit, bool, error)
}

func (handler *Handler) registerWorkflows(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/homes/listings/{listing_id}/media/{asset_action}", handler.resolveHomeMedia)
	mux.HandleFunc("POST /v1/classifieds/listings/{listing_id}/media/{asset_action}", handler.resolveClassifiedMedia)
	mux.HandleFunc("GET /v1/homes/owned", handler.ownedHomes)
	mux.HandleFunc("GET /v1/classifieds/owned", handler.ownedClassifieds)
	mux.HandleFunc("GET /v1/homes/inquiries", handler.inquiries)
	mux.HandleFunc("GET /v1/homes/visits", handler.visits)
	mux.HandleFunc("POST /v1/homes/inquiries/{inquiry_id}/transition", handler.inquiryTransition)
	mux.HandleFunc("POST /v1/homes/visits/{visit_id}/transition", handler.visitTransition)
}
func activityFilter(request *http.Request) (ActivityFilter, error) {
	limit, err := parseLimit(request.URL.Query().Get("limit"))
	return ActivityFilter{Limit: limit, Cursor: request.URL.Query().Get("cursor")}, err
}
func (handler *Handler) workflowScope(writer http.ResponseWriter, request *http.Request) (Actor, ActivityFilter, MarketplaceWorkflows, bool) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return Actor{}, ActivityFilter{}, nil, false
	}
	service, supported := handler.service.(MarketplaceWorkflows)
	if !supported {
		handler.problem(writer, request, ErrForbidden)
		return Actor{}, ActivityFilter{}, nil, false
	}
	filter, err := activityFilter(request)
	if err != nil {
		handler.problem(writer, request, err)
		return Actor{}, ActivityFilter{}, nil, false
	}
	return actor, filter, service, true
}
func (handler *Handler) ownedHomes(writer http.ResponseWriter, request *http.Request) {
	actor, filter, service, ok := handler.workflowScope(writer, request)
	if !ok {
		return
	}
	value, err := service.OwnedHomes(actor, filter)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, value)
}
func (handler *Handler) ownedClassifieds(writer http.ResponseWriter, request *http.Request) {
	actor, filter, service, ok := handler.workflowScope(writer, request)
	if !ok {
		return
	}
	value, err := service.OwnedClassifieds(actor, filter)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, value)
}
func (handler *Handler) inquiries(writer http.ResponseWriter, request *http.Request) {
	actor, filter, service, ok := handler.workflowScope(writer, request)
	if !ok {
		return
	}
	value, err := service.Inquiries(actor, filter)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, value)
}
func (handler *Handler) visits(writer http.ResponseWriter, request *http.Request) {
	actor, filter, service, ok := handler.workflowScope(writer, request)
	if !ok {
		return
	}
	value, err := service.Visits(actor, filter)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, value)
}
func (handler *Handler) inquiryTransition(writer http.ResponseWriter, request *http.Request) {
	actor, revision, ok := mutation(writer, request)
	if !ok {
		return
	}
	service, supported := handler.service.(MarketplaceWorkflows)
	if !supported {
		handler.problem(writer, request, ErrForbidden)
		return
	}
	var input ActivityTransition
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, replay, err := service.TransitionInquiry(actor, request.Header.Get("Idempotency-Key"), request.PathValue("inquiry_id"), revision, input)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, value, replay)
}
func (handler *Handler) visitTransition(writer http.ResponseWriter, request *http.Request) {
	actor, revision, ok := mutation(writer, request)
	if !ok {
		return
	}
	service, supported := handler.service.(MarketplaceWorkflows)
	if !supported {
		handler.problem(writer, request, ErrForbidden)
		return
	}
	var input ActivityTransition
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, replay, err := service.TransitionVisit(actor, request.Header.Get("Idempotency-Key"), request.PathValue("visit_id"), revision, input)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, value, replay)
}

type listingMediaAuthority interface {
	ResolveHomeMedia(Actor, string, string) (media.PrivatePresentation, error)
	ResolveClassifiedMedia(Actor, string, string) (media.PrivatePresentation, error)
}

func (handler *Handler) resolveHomeMedia(writer http.ResponseWriter, request *http.Request) {
	handler.resolveListingMedia(writer, request, true)
}
func (handler *Handler) resolveClassifiedMedia(writer http.ResponseWriter, request *http.Request) {
	handler.resolveListingMedia(writer, request, false)
}
func (handler *Handler) resolveListingMedia(writer http.ResponseWriter, request *http.Request, home bool) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	var input struct{}
	if !decodeJSON(writer, request, &input) {
		return
	}
	service, ok := handler.service.(listingMediaAuthority)
	if !ok {
		handler.problem(writer, request, media.ErrDependency)
		return
	}
	assetAction := request.PathValue("asset_action")
	if !strings.HasSuffix(assetAction, ":resolve") {
		handler.problem(writer, request, ErrNotFound)
		return
	}
	assetID := strings.TrimSuffix(assetAction, ":resolve")
	var value media.PrivatePresentation
	var err error
	if home {
		value, err = service.ResolveHomeMedia(actor, request.PathValue("listing_id"), assetID)
	} else {
		address := request.URL.Query().Get("viewer_address_id")
		if scoped, ok := handler.service.(classifiedDiscoveryMediaReader); ok {
			value, err = scoped.ResolveClassifiedMediaAt(actor, request.PathValue("listing_id"), assetID, address)
		} else if address != "" {
			err = ErrGeographyUnavailable
		} else {
			value, err = service.ResolveClassifiedMedia(actor, request.PathValue("listing_id"), assetID)
		}
	}
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, value)
}
