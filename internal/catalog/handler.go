package catalog

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
)

type Handler struct{ service *Service }

func (handler *Handler) viewerService(writer http.ResponseWriter, request *http.Request, tenant, country string) (*Service, func(), bool) {
	address := request.URL.Query().Get("viewer_address_id")
	subject := ""
	roles := "," + strings.ToUpper(strings.TrimSpace(request.Header.Get("X-Planext4u-Roles"))) + ","
	if strings.Contains(roles, ",CUSTOMER,") {
		subject = strings.TrimSpace(request.Header.Get("X-Planext4u-Subject"))
	}
	if handler.service.discovery != nil {
		writer.Header().Set("Cache-Control", "no-store")
	}
	application, close, err := handler.service.forViewer(request.Context(), commercialgeo.Scope{TenantID: tenant, Country: country, CustomerID: subject}, address)
	if handler.discoveryProblem(writer, request, err) {
		return nil, close, false
	}
	if err != nil {
		writeProblem(writer, request, 503, "CATALOG_UNAVAILABLE", "Catalog is temporarily unavailable.", true)
		return nil, close, false
	}
	return application, close, true
}

func (handler *Handler) discoveryProblem(writer http.ResponseWriter, request *http.Request, err error) bool {
	if errors.Is(err, ErrLocationRequired) {
		writeProblem(writer, request, 422, "CATALOG_LOCATION_REQUIRED", "Choose a current saved location to continue.", false)
		return true
	}
	if errors.Is(err, ErrDiscoveryUnavailable) {
		writeProblem(writer, request, 503, "CATALOG_LOCATION_UNAVAILABLE", "Catalog location checks are temporarily unavailable.", true)
		return true
	}
	return false
}

func NewHandler(service *Service) (http.Handler, error) {
	if service == nil {
		return nil, errors.New("catalog service is required")
	}
	handler := &Handler{service: service}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/home", handler.home)
	mux.HandleFunc("GET /v1/catalog/categories", handler.categories)
	mux.HandleFunc("GET /v1/catalog/locations", handler.locations)
	mux.HandleFunc("GET /v1/catalog/items", handler.items)
	mux.HandleFunc("GET /v1/catalog/items/{item_id}", handler.item)
	mux.HandleFunc("POST /v1/catalog/items/{item_id}/questions", handler.askQuestion)
	mux.HandleFunc("GET /v1/catalog/search", handler.search)
	mux.HandleFunc("GET /v1/catalog/suggestions", handler.suggestions)
	mux.HandleFunc("GET /v1/geocoding/search", handler.geocode)
	mux.HandleFunc("POST /v1/serviceability/check", handler.serviceability)
	return mux, nil
}

func (handler *Handler) locations(writer http.ResponseWriter, request *http.Request) {
	tenant, country, ok := requestScope(writer, request)
	if !ok {
		return
	}
	roles := "," + strings.ToUpper(strings.TrimSpace(request.Header.Get("X-Planext4u-Roles"))) + ","
	if !strings.Contains(roles, ",CUSTOMER,") {
		writeProblem(writer, request, 403, "CUSTOMER_REQUIRED", "A customer session is required.", false)
		return
	}
	page, err := handler.service.Locations(request.Context(), commercialgeo.Scope{TenantID: tenant, Country: country, CustomerID: strings.TrimSpace(request.Header.Get("X-Planext4u-Subject"))}, request.URL.Query().Get("cursor"))
	if handler.discoveryProblem(writer, request, err) {
		return
	}
	if err != nil {
		writeProblem(writer, request, 422, "CATALOG_REQUEST_INVALID", "The catalog location request is invalid.", false)
		return
	}
	writer.Header().Set("Cache-Control", "no-store")
	writeProjection(writer, ProjectionFresh, page)
}

func (handler *Handler) askQuestion(writer http.ResponseWriter, request *http.Request) {
	tenant, country, ok := requestScope(writer, request)
	if !ok {
		return
	}
	subject := strings.TrimSpace(request.Header.Get("X-Planext4u-Subject"))
	idempotencyKey := strings.TrimSpace(request.Header.Get("Idempotency-Key"))
	roles := "," + strings.ToUpper(strings.TrimSpace(request.Header.Get("X-Planext4u-Roles"))) + ","
	if !safeID(subject) || !strings.Contains(roles, ",CUSTOMER,") {
		writeProblem(writer, request, http.StatusForbidden, "CUSTOMER_REQUIRED", "A customer session is required.", false)
		return
	}
	defer request.Body.Close()
	var input AskQuestionInput
	decoder := json.NewDecoder(io.LimitReader(request.Body, 4*1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil {
		writeProblem(writer, request, http.StatusUnprocessableEntity, "QUESTION_INVALID", "Enter a question between 5 and 500 characters.", false)
		return
	}
	application, close, ok := handler.viewerService(writer, request, tenant, country)
	if !ok {
		return
	}
	defer close()
	if application.locationRequired {
		writeProblem(writer, request, 422, "CATALOG_LOCATION_REQUIRED", "Choose a saved location before contacting this seller.", false)
		return
	}
	value, err := application.AskQuestion(request.Context(), tenant, country, subject, request.PathValue("item_id"), idempotencyKey, input.Question)
	if handler.discoveryProblem(writer, request, err) {
		return
	}
	switch {
	case errors.Is(err, ErrNotFound):
		writeProblem(writer, request, http.StatusNotFound, "CATALOG_ITEM_NOT_FOUND", "The catalog item was not found.", false)
	case errors.Is(err, ErrQuestionLimit):
		writeProblem(writer, request, http.StatusTooManyRequests, "QUESTION_LIMIT_REACHED", "Wait for the seller to answer your existing questions.", true)
	case errors.Is(err, ErrIdempotencyConflict):
		writeProblem(writer, request, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "This request key was already used for a different question.", false)
	case err != nil:
		writeProblem(writer, request, http.StatusUnprocessableEntity, "QUESTION_INVALID", "Enter a question between 5 and 500 characters.", false)
	default:
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Cache-Control", "no-store")
		writer.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(writer).Encode(value)
	}
}

func (handler *Handler) suggestions(writer http.ResponseWriter, request *http.Request) {
	tenant, country, ok := requestScope(writer, request)
	if !ok {
		return
	}
	application, close, ok := handler.viewerService(writer, request, tenant, country)
	if !ok {
		return
	}
	defer close()
	values, status, err := application.Suggestions(request.Context(), tenant, country, request.URL.Query().Get("q"))
	if handler.discoveryProblem(writer, request, err) {
		return
	}
	if err != nil {
		writeProblem(writer, request, http.StatusUnprocessableEntity, "CATALOG_REQUEST_INVALID", "The suggestion request is invalid.", false)
		return
	}
	writeProjection(writer, status, map[string]any{"items": values, "discovery_location_required": application.locationRequired})
}

func (handler *Handler) geocode(writer http.ResponseWriter, request *http.Request) {
	tenant, country, ok := requestScope(writer, request)
	if !ok {
		return
	}
	values, err := handler.service.SearchGeocodes(request.Context(), tenant, country, request.URL.Query().Get("q"))
	writer.Header().Set("Cache-Control", "no-store")
	if errors.Is(err, ErrGeocodingUnavailable) {
		writeProblem(writer, request, http.StatusServiceUnavailable, "GEOCODING_UNAVAILABLE", "Location search is temporarily unavailable. Try again.", true)
		return
	}
	if err != nil {
		writeProblem(writer, request, http.StatusUnprocessableEntity, "GEOCODING_REQUEST_INVALID", "Enter at least two locality or pincode characters.", false)
		return
	}
	writeProjection(writer, ProjectionFresh, map[string]any{"items": values})
}

func (handler *Handler) home(writer http.ResponseWriter, request *http.Request) {
	tenant, country, ok := requestScope(writer, request)
	if !ok {
		return
	}
	application, close, ok := handler.viewerService(writer, request, tenant, country)
	if !ok {
		return
	}
	defer close()
	result, err := application.Home(request.Context(), tenant, country, request.URL.Query().Get("postal_code"))
	if handler.discoveryProblem(writer, request, err) {
		return
	}
	if err != nil {
		if errors.Is(err, ErrInvalidRequest) {
			writeProblem(writer, request, 422, "CATALOG_REQUEST_INVALID", "The service location is invalid.", false)
			return
		}
		writeProblem(writer, request, 503, "CATALOG_UNAVAILABLE", "Catalog is temporarily unavailable.", true)
		return
	}
	writeProjection(writer, result.ProjectionStatus, result)
}

func (handler *Handler) categories(writer http.ResponseWriter, request *http.Request) {
	tenant, country, ok := requestScope(writer, request)
	if !ok {
		return
	}
	result := handler.service.Categories(request.Context(), tenant, country)
	writeProjection(writer, result.ProjectionStatus, result)
}

func (handler *Handler) items(writer http.ResponseWriter, request *http.Request) {
	handler.itemPage(writer, request, request.URL.Query().Get("category_id"), "")
}

func (handler *Handler) search(writer http.ResponseWriter, request *http.Request) {
	handler.itemPage(writer, request, request.URL.Query().Get("category_id"), request.URL.Query().Get("q"))
}

func (handler *Handler) itemPage(writer http.ResponseWriter, request *http.Request, categoryID, query string) {
	tenant, country, ok := requestScope(writer, request)
	if !ok {
		return
	}
	limit := 20
	if raw := request.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeProblem(writer, request, 422, "CATALOG_REQUEST_INVALID", "The catalog request is invalid.", false)
			return
		}
		limit = parsed
	}
	application, close, ok := handler.viewerService(writer, request, tenant, country)
	if !ok {
		return
	}
	defer close()
	result, err := application.Items(request.Context(), tenant, country, categoryID, query, request.URL.Query().Get("cursor"), limit)
	if handler.discoveryProblem(writer, request, err) {
		return
	}
	if err != nil {
		writeProblem(writer, request, 422, "CATALOG_REQUEST_INVALID", "The catalog request is invalid.", false)
		return
	}
	writeProjection(writer, result.ProjectionStatus, result)
}

func (handler *Handler) item(writer http.ResponseWriter, request *http.Request) {
	tenant, country, ok := requestScope(writer, request)
	if !ok {
		return
	}
	application, close, ok := handler.viewerService(writer, request, tenant, country)
	if !ok {
		return
	}
	defer close()
	item, status, err := application.Item(request.Context(), tenant, country, request.PathValue("item_id"))
	if handler.discoveryProblem(writer, request, err) {
		return
	}
	if errors.Is(err, ErrNotFound) {
		writeProblem(writer, request, 404, "CATALOG_ITEM_NOT_FOUND", "The catalog item was not found.", false)
		return
	}
	if err != nil {
		writeProblem(writer, request, 422, "CATALOG_REQUEST_INVALID", "The catalog request is invalid.", false)
		return
	}
	writeProjection(writer, status, item)
}

func (handler *Handler) serviceability(writer http.ResponseWriter, request *http.Request) {
	defer request.Body.Close()
	var point GeoPoint
	decoder := json.NewDecoder(io.LimitReader(request.Body, 16*1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&point) != nil {
		writeProblem(writer, request, 422, "LOCATION_INVALID", "The location is invalid.", false)
		return
	}
	tenant, country, ok := requestScope(writer, request)
	if !ok {
		return
	}
	result, err := handler.service.CheckServiceability(tenant, country, point)
	if err != nil {
		writeProblem(writer, request, 422, "LOCATION_INVALID", "The location is invalid.", false)
		return
	}
	writeProjection(writer, ProjectionFresh, result)
}

func requestScope(writer http.ResponseWriter, request *http.Request) (string, string, bool) {
	tenant := strings.TrimSpace(request.Header.Get("X-Planext4u-Tenant"))
	country := strings.TrimSpace(request.Header.Get("X-Planext4u-Country"))
	if !safeID(tenant) || len(country) != 2 {
		writeProblem(writer, request, http.StatusUnauthorized, "REQUEST_SCOPE_INVALID", "The authenticated request scope is invalid.", false)
		return "", "", false
	}
	return tenant, country, true
}

func writeProjection(writer http.ResponseWriter, status ProjectionStatus, value any) {
	writer.Header().Set("Content-Type", "application/json")
	if writer.Header().Get("Cache-Control") == "" {
		writer.Header().Set("Cache-Control", "private, max-age=30, stale-if-error=300")
	}
	writer.Header().Set("X-Projection-Status", string(status))
	_ = json.NewEncoder(writer).Encode(value)
}

func writeProblem(writer http.ResponseWriter, request *http.Request, status int, code, message string, retryable bool) {
	correlation := request.Header.Get("X-Correlation-ID")
	if correlation == "" {
		correlation = "unavailable"
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(map[string]any{"error": map[string]any{"code": code, "message": message, "correlation_id": correlation,
		"retryable": retryable, "field_errors": []any{}, "details": map[string]any{}}})
}
