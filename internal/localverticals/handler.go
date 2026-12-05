package localverticals

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type Application interface {
	SearchHomes(Actor, HomeSearch) (HomePage, error)
	Home(Actor, string) (HomeListing, error)
	CreateHome(Actor, string, HomeListingRequest) (HomeListing, bool, error)
	PublishHome(Actor, string, string, int64) (HomeListing, bool, error)
	EstimateHome(Actor, string) (HomeEstimate, error)
	Inquire(Actor, string, string, string) (Inquiry, bool, error)
	ScheduleVisit(Actor, string, string, time.Time) (Visit, bool, error)
	UpgradeHome(Actor, string, string, string) (HomeListing, bool, error)
	BrowseClassifieds(Actor, ClassifiedSearch) (ClassifiedPage, error)
	Classified(Actor, string) (ClassifiedListing, error)
	CreateClassified(Actor, string, ClassifiedRequest) (ClassifiedListing, bool, error)
	RevealContact(Actor, string, ContactRequest) (ClassifiedListing, error)
	RepostClassified(Actor, string, string) (ClassifiedListing, bool, error)
	ReportClassified(Actor, string, string, ReportRequest) (ClassifiedListing, bool, error)
	UpgradeClassified(Actor, string, string, string) (ClassifiedListing, bool, error)
	ExpireClassifieds(Actor) (int, error)
}

type Handler struct{ service Application }

func NewHandler(service Application) (http.Handler, error) {
	if service == nil {
		return nil, ErrInvalidRequest
	}
	handler := &Handler{service: service}
	mux := http.NewServeMux()
	handler.registerWorkflows(mux)
	handler.registerPlanSessions(mux)
	handler.registerOwnerCommands(mux)
	mux.HandleFunc("GET /v1/homes/listings", handler.homes)
	mux.HandleFunc("POST /v1/homes/listings", handler.createHome)
	mux.HandleFunc("GET /v1/homes/listings/{listing_id}", handler.home)
	mux.HandleFunc("POST /v1/homes/listings/{listing_id}/publish", handler.publishHome)
	mux.HandleFunc("GET /v1/homes/listings/{listing_id}/estimate", handler.homeEstimate)
	mux.HandleFunc("GET /v1/homes/listings/{listing_id}/valuation", handler.homeValuation)
	mux.HandleFunc("POST /v1/homes/listings/{listing_id}/inquiries", handler.homeInquiry)
	mux.HandleFunc("POST /v1/homes/listings/{listing_id}/visits", handler.homeVisit)
	mux.HandleFunc("POST /v1/homes/listings/{listing_id}/upgrade", handler.homeUpgrade)
	mux.HandleFunc("GET /v1/classifieds/listings", handler.classifieds)
	mux.HandleFunc("GET /v1/classifieds/geography", handler.classifiedGeography)
	mux.HandleFunc("GET /v1/classifieds/viewer-locations", handler.classifiedViewerLocations)
	mux.HandleFunc("POST /v1/classifieds/listings", handler.createClassified)
	mux.HandleFunc("GET /v1/classifieds/listings/{listing_id}", handler.classified)
	mux.HandleFunc("POST /v1/classifieds/listings/{listing_id}/contact", handler.classifiedContact)
	mux.HandleFunc("POST /v1/classifieds/listings/{listing_id}/repost", handler.classifiedRepost)
	mux.HandleFunc("POST /v1/classifieds/listings/{listing_id}/reports", handler.classifiedReport)
	mux.HandleFunc("POST /v1/classifieds/listings/{listing_id}/upgrade", handler.classifiedUpgrade)
	mux.HandleFunc("POST /v1/classifieds/retention/expire", handler.expireClassifieds)
	return mux, nil
}

func (handler *Handler) homes(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	minPrice, minErr := parseInt(request.URL.Query().Get("min_price"))
	maxPrice, maxErr := parseInt(request.URL.Query().Get("max_price"))
	limit, limitErr := parseLimit(request.URL.Query().Get("limit"))
	centerLat, centerLon, radius, geoErr := parseHomeGeo(request.URL.Query())
	if geoErr != nil || minErr != nil || maxErr != nil || limitErr != nil {
		handler.problem(writer, request, ErrInvalidRequest)
		return
	}
	values, err := handler.service.SearchHomes(actor, HomeSearch{CenterLatitude: centerLat, CenterLongitude: centerLon, RadiusKM: radius, Query: request.URL.Query().Get("q"), Locality: request.URL.Query().Get("locality"), PropertyType: request.URL.Query().Get("property_type"), Purpose: request.URL.Query().Get("purpose"), MinPrice: minPrice, MaxPrice: maxPrice, Cursor: request.URL.Query().Get("cursor"), Limit: limit})
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, publicHomes(values))
}

func (handler *Handler) createHome(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	var input HomeListingRequest
	if !decodeHomeJSON(writer, request, &input) {
		return
	}
	value, replay, err := handler.service.CreateHome(actor, request.Header.Get("Idempotency-Key"), input)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusCreated, value.Revision, value, replay)
}

func (handler *Handler) home(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	value, err := handler.service.Home(actor, request.PathValue("listing_id"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, publicHome(value), false)
}

func (handler *Handler) publishHome(writer http.ResponseWriter, request *http.Request) {
	actor, revision, ok := mutation(writer, request)
	if !ok {
		return
	}
	value, replay, err := handler.service.PublishHome(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), revision)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, value, replay)
}

func (handler *Handler) homeEstimate(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	value, err := handler.service.EstimateHome(actor, request.PathValue("listing_id"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	if legacyEstimate(value) == nil {
		handler.problem(writer, request, ErrValuationUnavailable)
		return
	}
	writeJSON(writer, http.StatusOK, value)
}

func (handler *Handler) homeValuation(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	value, err := handler.service.EstimateHome(actor, request.PathValue("listing_id"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, value)
}

func (handler *Handler) homeInquiry(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	var input struct {
		Message string `json:"message"`
	}
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, replay, err := handler.service.Inquire(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), input.Message)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeReplay(writer, http.StatusCreated, value, replay)
}

func (handler *Handler) homeVisit(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	var input struct {
		ScheduledAt time.Time `json:"scheduled_at"`
	}
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, replay, err := handler.service.ScheduleVisit(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), input.ScheduledAt)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeReplay(writer, http.StatusCreated, value, replay)
}

func (handler *Handler) homeUpgrade(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	var input struct {
		Plan string `json:"plan"`
	}
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, replay, err := handler.service.UpgradeHome(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), input.Plan)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, value, replay)
}

func (handler *Handler) classifieds(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	limit, limitErr := parseLimit(request.URL.Query().Get("limit"))
	if limitErr != nil {
		handler.problem(writer, request, ErrInvalidRequest)
		return
	}
	minSalary, e1 := classifiedInteger(request, "salary_min_minor")
	maxSalary, e2 := classifiedInteger(request, "salary_max_minor")
	minAge, e3 := classifiedInteger(request, "age_min")
	maxAge, e4 := classifiedInteger(request, "age_max")
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || minAge > 100 || maxAge > 100 {
		handler.problem(writer, request, ErrInvalidRequest)
		return
	}
	q := request.URL.Query()
	values, err := handler.service.BrowseClassifieds(actor, ClassifiedSearch{Query: q.Get("q"), Category: q.Get("category"), Locality: q.Get("locality"), Cursor: q.Get("cursor"), Limit: limit, GeographyKind: q.Get("geography_kind"), GeographyID: q.Get("geography_id"), EmploymentType: q.Get("employment_type"), WorkMode: q.Get("work_mode"), MinSalaryMinor: minSalary, MaxSalaryMinor: maxSalary, SalaryPeriod: q.Get("salary_period"), MinimumAge: int(minAge), MaximumAge: int(maxAge), Gender: q.Get("gender"), ViewerAddressID: q.Get("viewer_address_id")})
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, publicClassifieds(values))
}

func (handler *Handler) createClassified(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	var input ClassifiedRequest
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, replay, err := handler.service.CreateClassified(actor, request.Header.Get("Idempotency-Key"), input)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusCreated, value.Revision, value, replay)
}

func (handler *Handler) classified(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	var value ClassifiedListing
	var err error
	address := request.URL.Query().Get("viewer_address_id")
	if scoped, ok := handler.service.(classifiedDiscoveryReader); ok {
		value, err = scoped.ClassifiedAt(actor, request.PathValue("listing_id"), address)
	} else if address != "" {
		err = ErrGeographyUnavailable
	} else {
		value, err = handler.service.Classified(actor, request.PathValue("listing_id"))
	}
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, publicClassified(value), false)
}

func (handler *Handler) classifiedContact(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	var input ContactRequest
	if !decodeJSON(writer, request, &input) {
		return
	}
	var value ClassifiedListing
	var err error
	address := request.URL.Query().Get("viewer_address_id")
	if scoped, ok := handler.service.(classifiedDiscoveryReader); ok {
		value, err = scoped.RevealContactAt(actor, request.PathValue("listing_id"), input, address)
	} else if address != "" {
		err = ErrGeographyUnavailable
	} else {
		value, err = handler.service.RevealContact(actor, request.PathValue("listing_id"), input)
	}
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, ClassifiedContactDisclosure{ListingID: value.ID, Contact: value.ContactRevealed})
}

func (handler *Handler) classifiedRepost(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	value, replay, err := handler.service.RepostClassified(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, value, replay)
}

func (handler *Handler) classifiedReport(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	var input ReportRequest
	if !decodeJSON(writer, request, &input) {
		return
	}
	var value ClassifiedListing
	var replay bool
	var err error
	address := request.URL.Query().Get("viewer_address_id")
	if scoped, ok := handler.service.(classifiedDiscoveryReporter); ok {
		value, replay, err = scoped.ReportClassifiedAt(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), input, address)
	} else if address != "" {
		err = ErrGeographyUnavailable
	} else {
		value, replay, err = handler.service.ReportClassified(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), input)
	}
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusAccepted, value.Revision, publicClassified(value), replay)
}

func (handler *Handler) classifiedUpgrade(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	var input struct {
		Plan string `json:"plan"`
	}
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, replay, err := handler.service.UpgradeClassified(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), input.Plan)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, value, replay)
}

func (handler *Handler) expireClassifieds(writer http.ResponseWriter, request *http.Request) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return
	}
	count, err := handler.service.ExpireClassifieds(actor)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]int{"expired": count})
}

func (handler *Handler) problem(writer http.ResponseWriter, request *http.Request, err error) {
	status, code, message := http.StatusInternalServerError, "LOCAL_VERTICAL_INTERNAL", "The local marketplace request could not be completed."
	switch {
	case errors.Is(err, ErrGeographyUnavailable):
		status, code, message = http.StatusServiceUnavailable, "CLASSIFIED_GEOGRAPHY_UNAVAILABLE", "Registered geographic discovery is temporarily unavailable."
	case errors.Is(err, ErrValuationUnavailable):
		status, code, message = http.StatusServiceUnavailable, "HOME_VALUATION_UNAVAILABLE", "A current market estimate is unavailable."
	case errors.Is(err, ErrPlanUnavailable):
		status, code, message = http.StatusServiceUnavailable, "LISTING_PLAN_UNAVAILABLE", "Secure listing plan checkout is temporarily unavailable."
	case errors.Is(err, ErrPlanUnverified):
		status, code, message = http.StatusConflict, "LISTING_PLAN_UNVERIFIED", "A captured purchase for this listing and plan is required. Check the secure purchase status."
	case errors.Is(err, media.ErrDependency):
		status, code, message = http.StatusServiceUnavailable, "PRIVATE_MEDIA_UNAVAILABLE", "Private media verification is temporarily unavailable."
	case errors.Is(err, media.ErrNotFound) || errors.Is(err, media.ErrExpired) || errors.Is(err, media.ErrConflict) || errors.Is(err, media.ErrInvalidRequest):
		status, code, message = http.StatusUnprocessableEntity, "PRIVATE_MEDIA_REFERENCE_INVALID", "A ready, owned media asset of the required purpose is required."

	case errors.Is(err, ErrInvalidRequest):
		status, code, message = http.StatusUnprocessableEntity, "LOCAL_VERTICAL_REQUEST_INVALID", "The local marketplace request is invalid."
	case errors.Is(err, ErrNotFound):
		status, code, message = http.StatusNotFound, "LOCAL_VERTICAL_NOT_FOUND", "The local marketplace resource was not found."
	case errors.Is(err, ErrForbidden):
		status, code, message = http.StatusForbidden, "LOCAL_VERTICAL_FORBIDDEN", "This action is not permitted."
	case errors.Is(err, ErrMFARequired):
		status, code, message = http.StatusForbidden, "LOCAL_VERTICAL_MFA_REQUIRED", "A verified MFA session is required."
	case errors.Is(err, ErrConflict):
		status, code, message = http.StatusConflict, "LOCAL_VERTICAL_REVISION_CONFLICT", "The resource changed; refresh before retrying."
	case errors.Is(err, ErrIdempotencyConflict):
		status, code, message = http.StatusConflict, "LOCAL_VERTICAL_IDEMPOTENCY_CONFLICT", "The idempotency key was reused for a different request."
	}
	writeJSON(writer, status, map[string]any{"error": map[string]any{"code": code, "message": message, "correlation_id": request.Header.Get("X-Correlation-ID"), "retryable": status >= 500, "field_errors": []any{}, "details": map[string]any{}}})
}

func actorFrom(writer http.ResponseWriter, request *http.Request) (Actor, bool) {
	actor := Actor{TenantID: strings.TrimSpace(request.Header.Get("X-Planext4u-Tenant")), Country: strings.TrimSpace(request.Header.Get("X-Planext4u-Country")), Subject: strings.TrimSpace(request.Header.Get("X-Planext4u-Subject")), Roles: strings.Split(request.Header.Get("X-Planext4u-Roles"), ","), MFAVerified: strings.EqualFold(request.Header.Get("X-Planext4u-MFA"), "verified")}
	if !validActor(actor) {
		writeJSON(writer, http.StatusForbidden, map[string]any{"error": map[string]any{"code": "LOCAL_VERTICAL_SCOPE_REQUIRED", "message": "The authenticated scope is incomplete."}})
		return Actor{}, false
	}
	return actor, true
}
func mutation(writer http.ResponseWriter, request *http.Request) (Actor, int64, bool) {
	actor, ok := actorFrom(writer, request)
	if !ok {
		return Actor{}, 0, false
	}
	revision, err := strconv.ParseInt(strings.Trim(strings.TrimSpace(request.Header.Get("If-Match")), `"`), 10, 64)
	if err != nil || revision < 1 || !validKey(request.Header.Get("Idempotency-Key")) {
		writeJSON(writer, http.StatusUnprocessableEntity, map[string]any{"error": map[string]any{"code": "LOCAL_VERTICAL_REQUEST_INVALID", "message": "Idempotency-Key and If-Match are required."}})
		return Actor{}, 0, false
	}
	return actor, revision, true
}
func decodeJSON(writer http.ResponseWriter, request *http.Request, destination any) bool {
	defer request.Body.Close()
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 128*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeJSON(writer, http.StatusUnprocessableEntity, map[string]any{"error": map[string]any{"code": "LOCAL_VERTICAL_REQUEST_INVALID", "message": "The request body is invalid."}})
		return false
	}
	return true
}

func decodeHomeJSON(writer http.ResponseWriter, request *http.Request, input *HomeListingRequest) bool {
	var wire struct {
		HomeListingRequest
		Latitude  *float64 `json:"latitude"`
		Longitude *float64 `json:"longitude"`
	}
	if !decodeJSON(writer, request, &wire) {
		return false
	}
	if wire.Latitude == nil || wire.Longitude == nil {
		writeJSON(writer, http.StatusUnprocessableEntity, map[string]any{"error": map[string]any{"code": "LOCAL_VERTICAL_REQUEST_INVALID", "message": "Explicit property latitude and longitude are required."}})
		return false
	}
	*input = wire.HomeListingRequest
	input.Latitude, input.Longitude = *wire.Latitude, *wire.Longitude
	return true
}
func parseInt(value string) (int64, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	return strconv.ParseInt(value, 10, 64)
}
func parseLimit(value string) (int, error) {
	if strings.TrimSpace(value) == "" {
		return defaultListingPageSize, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 1 || limit > maximumListingPageSize {
		return 0, ErrInvalidRequest
	}
	return limit, nil
}
func writeResource(writer http.ResponseWriter, status int, revision int64, value any, replay bool) {
	writer.Header().Set("ETag", fmt.Sprintf(`"%d"`, revision))
	writeReplay(writer, status, value, replay)
}
func writeReplay(writer http.ResponseWriter, status int, value any, replay bool) {
	if replay {
		writer.Header().Set("Idempotency-Replayed", "true")
	}
	writeJSON(writer, status, value)
}
func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(homeHTTPResponse(value))
}
