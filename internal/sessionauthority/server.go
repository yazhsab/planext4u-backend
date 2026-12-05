package sessionauthority

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

type Reader interface {
	Check(context.Context, Scope) (Decision, error)
	Ready(context.Context) error
}
type Server struct {
	reader Reader
	key    []byte
	now    func() time.Time
}

func NewServer(reader Reader, key []byte, now func() time.Time) (http.Handler, error) {
	if reader == nil || !keyValid(key) {
		return nil, ErrInvalid
	}
	if now == nil {
		now = time.Now
	}
	return &Server{reader: reader, key: append([]byte(nil), key...), now: now}, nil
}
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != "POST" || r.URL.Path != Path || r.URL.RawQuery != "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer r.Body.Close()
	raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if e != nil || len(r.Header.Values(SignatureHeader)) != 1 || !hmac.Equal([]byte(r.Header.Get(SignatureHeader)), []byte(requestSignature(s.key, raw))) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var req request
	if !decode(raw, &req) || !fresh(req, s.now()) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	deadline := time.UnixMilli(req.Deadline)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	value := response{Version: Version, Kind: req.Kind, Nonce: req.Nonce, State: "CURRENT", Decision: Decision{Scope: req.Scope, Roles: []string{}, ValidUntil: deadline}}
	status := http.StatusOK
	if req.Kind == "READY" {
		value.State = "READY"
		e = s.reader.Ready(ctx)
	} else {
		var d Decision
		d, e = s.reader.Check(ctx, req.Scope)
		if e == nil {
			if !d.Allowed || d.Scope != req.Scope || !RolesValid(d.Roles) || !s.now().Before(d.ValidUntil) {
				e = ErrUnavailable
			} else {
				if deadline.Before(d.ValidUntil) {
					d.ValidUntil = deadline
				}
				value.Decision = d
			}
		}
	}
	if e != nil {
		if req.Kind == "READY" || !errors.Is(e, ErrDenied) {
			status = http.StatusServiceUnavailable
			value.State = "UNAVAILABLE"
		}
	}
	if !s.now().Before(deadline) || !s.now().Before(value.Decision.ValidUntil) {
		status = http.StatusServiceUnavailable
		value.State = "UNAVAILABLE"
		value.Decision.Allowed = false
		value.Decision.Roles = []string{}
	}
	value.Observed = s.now().UnixMilli()
	body, _ := json.Marshal(value)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(SignatureHeader, responseSignature(s.key, r.Header.Get(SignatureHeader), status, body))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
