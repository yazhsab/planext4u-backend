package accountexport

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/yazhsab/planext4u-backend/internal/gateway"
)

type Handler struct {
	service  *Service
	verifier gateway.Verifier
	mux      *http.ServeMux
}

func NewHandler(s *Service, v gateway.Verifier) (*Handler, error) {
	if s == nil || v == nil {
		return nil, ErrInvalid
	}
	h := &Handler{service: s, verifier: v, mux: http.NewServeMux()}
	h.mux.HandleFunc("POST /v1/me/data-export-jobs", h.create)
	h.mux.HandleFunc("GET /v1/me/data-export-jobs", h.list)
	h.mux.HandleFunc("GET /v1/me/data-export-jobs/{job_id}", h.get)
	h.mux.HandleFunc("POST /v1/me/data-export-jobs/{job_id}/resume", h.resume)
	h.mux.HandleFunc("GET /v1/me/data-export-jobs/{job_id}/download", h.download)
	return h, nil
}
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	h.mux.ServeHTTP(w, r)
}
func ActorFromRequest(r *http.Request, v gateway.Verifier) (Actor, string, error) {
	raw := r.Header.Get("Authorization")
	parts := strings.Split(raw, " ")
	if len(parts) != 2 || parts[0] != "Bearer" || parts[1] == "" || len(r.Header.Values("Authorization")) != 1 {
		return Actor{}, "", ErrAuthRequired
	}
	p, e := v.Verify(r.Context(), parts[1])
	if e != nil {
		return Actor{}, "", ErrAuthRequired
	}
	a := Actor{Scope: Scope{TenantID: p.TenantID, Country: p.Country, SubjectID: p.Subject}, SessionID: p.SessionID, Roles: p.Roles}
	if !validActor(a) {
		return Actor{}, "", ErrForbidden
	}
	return a, parts[1], nil
}
func decodeRequest(w http.ResponseWriter, r *http.Request, out any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(out); e != nil {
		return ErrInvalid
	}
	var more any
	if d.Decode(&more) != io.EOF {
		return ErrInvalid
	}
	return nil
}
func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	a, token, e := ActorFromRequest(r, h.verifier)
	var in CreateRequest
	if e == nil {
		e = decodeRequest(w, r, &in)
	}
	var j Job
	if e == nil {
		j, e = h.service.Create(r.Context(), a, r.Header.Get("Idempotency-Key"), in, token)
	}
	if e != nil {
		writeError(w, e)
		return
	}
	writeJSON(w, 202, j)
}
func (h *Handler) resume(w http.ResponseWriter, r *http.Request) {
	a, token, e := ActorFromRequest(r, h.verifier)
	var in ResumeRequest
	if e == nil {
		e = decodeRequest(w, r, &in)
	}
	var j Job
	if e == nil {
		j, e = h.service.Resume(r.Context(), a, r.PathValue("job_id"), r.Header.Get("Idempotency-Key"), in, token)
	}
	if e != nil {
		writeError(w, e)
		return
	}
	writeJSON(w, 202, j)
}
func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	a, _, e := ActorFromRequest(r, h.verifier)
	var j Job
	if e == nil {
		j, e = h.service.Get(r.Context(), a, r.PathValue("job_id"))
	}
	if e != nil {
		writeError(w, e)
		return
	}
	writeJSON(w, 200, j)
}
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	a, _, e := ActorFromRequest(r, h.verifier)
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var parse error
		limit, parse = strconv.Atoi(raw)
		if parse != nil {
			e = ErrInvalid
		}
	}
	var page JobPage
	if e == nil {
		page, e = h.service.List(r.Context(), a, r.URL.Query().Get("after"), limit)
	}
	if e != nil {
		writeError(w, e)
		return
	}
	writeJSON(w, 200, page)
}
func (h *Handler) download(w http.ResponseWriter, r *http.Request) {
	a, _, e := ActorFromRequest(r, h.verifier)
	if e != nil {
		writeError(w, e)
		return
	}
	reader, info, e := h.service.Download(r.Context(), a, r.PathValue("job_id"))
	if e != nil {
		writeError(w, e)
		return
	}
	defer reader.Close()
	w.Header().Set("Content-Type", ArtifactContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(info.ByteLength, 10))
	w.Header().Set("Content-Disposition", `attachment; filename="`+info.FileName+`"`)
	w.Header().Set("X-Content-SHA256", info.SHA256)
	w.Header().Del("Content-Encoding")
	w.WriteHeader(200)
	_, _ = io.CopyN(w, reader, info.ByteLength)
}
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func writeError(w http.ResponseWriter, e error) {
	status, code, retry := 503, "EXPORT_UNAVAILABLE", true
	switch {
	case errors.Is(e, ErrInvalid):
		status, code, retry = 400, "EXPORT_REQUEST_INVALID", false
	case errors.Is(e, ErrAuthRequired):
		status, code, retry = 401, "AUTHENTICATION_REQUIRED", false
	case errors.Is(e, ErrForbidden):
		status, code, retry = 403, "EXPORT_FORBIDDEN", false
	case errors.Is(e, ErrNotFound):
		status, code, retry = 404, "EXPORT_NOT_FOUND", false
	case errors.Is(e, ErrExpired):
		status, code, retry = 410, "EXPORT_EXPIRED", false
	case errors.Is(e, ErrConflict):
		status, code, retry = 409, "IDEMPOTENCY_KEY_REUSED", false
	case errors.Is(e, ErrNotReady):
		status, code, retry = 409, "EXPORT_NOT_READY", false
	case errors.Is(e, ErrTooLarge):
		status, code, retry = 413, "EXPORT_TOO_LARGE", false
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": "The account export request could not be completed.", "retryable": retry}})
}
