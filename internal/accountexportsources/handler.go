package accountexportsources

import (
	"encoding/json"
	"errors"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// NewHandler must be mounted only on the internal gateway-authenticated
// listener. The normal user JWT is verified independently of administrative
// cookies and caller headers. The database independently rechecks this session.
func NewHandler(source ae.Source, group string, verifier gateway.Verifier) (http.Handler, error) {
	if source == nil || verifier == nil || len(Registry(group)) == 0 {
		return nil, ae.ErrInvalid
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/export-sources/"+group+"/{dataset}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		bearer := strings.Fields(r.Header.Get("Authorization"))
		if len(bearer) != 2 || !strings.EqualFold(bearer[0], "Bearer") {
			sourceProblem(w, http.StatusUnauthorized, "AUTH_REQUIRED")
			return
		}
		principal, err := verifier.Verify(r.Context(), bearer[1])
		if err != nil {
			sourceProblem(w, http.StatusUnauthorized, "AUTH_REQUIRED")
			return
		}
		actor := ae.Actor{Scope: ae.Scope{TenantID: principal.TenantID, Country: principal.Country, SubjectID: principal.Subject}, SessionID: principal.SessionID, Roles: principal.Roles}
		if !validActor(actor) {
			sourceProblem(w, http.StatusUnauthorized, "AUTH_REQUIRED")
			return
		}
		if len(r.URL.RawQuery) > 8192 {
			sourceProblem(w, http.StatusBadRequest, "INVALID_REQUEST")
			return
		}
		q, parseErr := url.ParseQuery(r.URL.RawQuery)
		if parseErr != nil {
			sourceProblem(w, http.StatusBadRequest, "INVALID_REQUEST")
			return
		}
		for key, values := range q {
			if len(values) != 1 || (key != "job_id" && key != "cutoff_at" && key != "cursor" && key != "limit") {
				sourceProblem(w, http.StatusBadRequest, "INVALID_REQUEST")
				return
			}
		}
		cutoff, err := time.Parse(time.RFC3339Nano, q.Get("cutoff_at"))
		if err != nil {
			sourceProblem(w, http.StatusBadRequest, "INVALID_REQUEST")
			return
		}
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > ae.MaxPageRecords {
			sourceProblem(w, http.StatusBadRequest, "INVALID_REQUEST")
			return
		}
		page, err := source.Page(r.Context(), actor, ae.SourceRequest{JobID: q.Get("job_id"), Dataset: r.PathValue("dataset"), CutoffAt: cutoff, Cursor: q.Get("cursor"), Limit: limit})
		if err != nil {
			status, code := http.StatusServiceUnavailable, "SOURCE_UNAVAILABLE"
			switch {
			case errors.Is(err, ae.ErrAuthRequired), errors.Is(err, ae.ErrForbidden):
				status, code = http.StatusUnauthorized, "AUTH_REQUIRED"
			case errors.Is(err, ae.ErrNotFound):
				status, code = http.StatusNotFound, "DATASET_NOT_FOUND"
			case errors.Is(err, ae.ErrInvalid):
				status, code = http.StatusBadRequest, "INVALID_REQUEST"
			case errors.Is(err, ae.ErrTooLarge):
				status, code = http.StatusRequestEntityTooLarge, "SOURCE_PAGE_TOO_LARGE"
			}
			sourceProblem(w, status, code)
			return
		}
		raw, err := json.Marshal(page)
		if err != nil {
			sourceProblem(w, http.StatusServiceUnavailable, "SOURCE_UNAVAILABLE")
			return
		}
		if len(raw) > int(ae.MaxPageBytes) {
			sourceProblem(w, http.StatusRequestEntityTooLarge, "SOURCE_PAGE_TOO_LARGE")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	})
	return mux, nil
}
func sourceProblem(w http.ResponseWriter, status int, code string) {
	message := "The account export source is temporarily unavailable."
	switch status {
	case http.StatusUnauthorized:
		message = "Sign in again to continue the account export."
	case http.StatusBadRequest:
		message = "The account export source request is invalid."
	case http.StatusNotFound:
		message = "The account export dataset is not available."
	case http.StatusRequestEntityTooLarge:
		message = "The account export source exceeds its technical page limit."
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message, "correlation_id": "corr-unavailable", "retryable": status >= 500, "field_errors": []any{}, "details": map[string]any{}}})
}
