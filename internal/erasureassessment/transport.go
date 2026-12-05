package erasureassessment

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
)

const (
	Path             = "/internal/v1/identity-erasure-assessment"
	signatureHeader  = "X-Planext4u-Erasure-Assessment"
	requestPurpose   = "p4u-identity-erasure-assessment-request-v1"
	responsePurpose  = "p4u-identity-erasure-assessment-response-v1"
	lifetime         = 2 * time.Second
	maxBody          = 4 << 10
	allowedClockSkew = time.Second
)

type assessmentRequest struct {
	Scope    Scope  `json:"scope"`
	Nonce    string `json:"nonce"`
	Issued   int64  `json:"issued_at_ms"`
	Deadline int64  `json:"deadline_ms"`
}

func (r assessmentRequest) fresh(now time.Time) bool {
	nonce, err := hex.DecodeString(r.Nonce)
	return err == nil && len(nonce) == 16 && r.Scope.Valid() && r.Issued > 0 && r.Deadline > r.Issued &&
		r.Deadline-r.Issued <= lifetime.Milliseconds() && now.UnixMilli() < r.Deadline &&
		r.Issued <= now.Add(allowedClockSkew).UnixMilli()
}

func sign(key []byte, purpose, binding string, body []byte) string {
	digest := sha256.Sum256(body)
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, purpose+"\n"+binding+"\n"+hex.EncodeToString(digest[:]))
	return hex.EncodeToString(mac.Sum(nil))
}

func requestSignature(key, body []byte) string {
	return sign(key, requestPurpose, "POST\n"+Path, body)
}

func responseSignature(key []byte, requestProof string, status int, body []byte) string {
	return sign(key, responsePurpose, requestProof+"\n"+strconv.Itoa(status), body)
}

func verified(header http.Header, signature string) bool {
	values := header.Values(signatureHeader)
	return len(values) == 1 && hmac.Equal([]byte(values[0]), []byte(signature))
}

func decode(data []byte, output any) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(output) == nil && errors.Is(decoder.Decode(new(any)), io.EOF)
}

func validKey(key []byte) bool { return len(key) >= 32 && len(key) <= 64 }

type Reader interface {
	Assess(context.Context, Scope) (Result, error)
}

// NewServer uses a key dedicated to identity erasure assessment. The proof
// authenticates the request body and binds the response to that exact request.
func NewServer(reader Reader, key []byte) (http.Handler, error) {
	if reader == nil || !validKey(key) {
		return nil, ErrInvalid
	}
	key = bytes.Clone(key)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost || r.URL.EscapedPath() != Path || r.URL.RawQuery != "" || r.URL.ForceQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		defer r.Body.Close()
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil || !verified(r.Header, requestSignature(key, data)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var input assessmentRequest
		if !decode(data, &input) || !input.fresh(time.Now()) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), time.UnixMilli(input.Deadline))
		defer cancel()
		result, err := reader.Assess(ctx, input.Scope)
		var body []byte
		status := http.StatusServiceUnavailable
		switch {
		case ctx.Err() != nil || !input.fresh(time.Now()):
		case errors.Is(err, ErrNotFound) && input.Scope.Jurisdiction == Global:
			status = http.StatusNotFound
		case errors.Is(err, ErrDenied):
			status = http.StatusForbidden
		case err == nil && result.ValidFor(input.Scope.Jurisdiction):
			body, err = json.Marshal(result)
			if err == nil {
				status = http.StatusOK
				w.Header().Set("Content-Type", "application/json")
			}
		}
		proof := r.Header.Get(signatureHeader)
		w.Header().Set(signatureHeader, responseSignature(key, proof, status, body))
		w.WriteHeader(status)
		if len(body) != 0 {
			_, _ = w.Write(body)
		}
	}), nil
}

type Client struct {
	url *url.URL
	key []byte
	hc  *http.Client
}

func NewClient(base string, key []byte, development bool) (*Client, error) {
	u, err := sessionauthority.ValidateURL(base, development)
	if err != nil || u.ForceQuery || !validKey(key) {
		return nil, ErrInvalid
	}
	u.Path = Path
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	transport.ResponseHeaderTimeout = time.Second
	transport.MaxResponseHeaderBytes = maxBody
	transport.MaxConnsPerHost = 16
	return &Client{
		url: u, key: bytes.Clone(key),
		hc: &http.Client{
			Transport: transport,
			Timeout:   lifetime,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (c *Client) CloseIdleConnections() { c.hc.CloseIdleConnections() }

func (c *Client) Assess(ctx context.Context, scope Scope) (Result, error) {
	if ctx == nil || !scope.Valid() {
		return Result{}, ErrInvalid
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return Result{}, ErrUnavailable
	}
	now := time.Now()
	input := assessmentRequest{Scope: scope, Nonce: hex.EncodeToString(nonce[:]),
		Issued: now.UnixMilli(), Deadline: now.Add(lifetime).UnixMilli()}
	data, err := json.Marshal(input)
	if err != nil {
		return Result{}, ErrUnavailable
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url.String(), bytes.NewReader(data))
	if err != nil {
		return Result{}, ErrUnavailable
	}
	proof := requestSignature(c.key, data)
	request.Header.Set(signatureHeader, proof)
	request.Header.Set("Content-Type", "application/json")
	reply, err := c.hc.Do(request)
	if err != nil {
		return Result{}, ErrUnavailable
	}
	defer reply.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(reply.Body, maxBody+1))
	received := time.Now()
	if err != nil || len(raw) > maxBody || !input.fresh(received) ||
		!verified(reply.Header, responseSignature(c.key, proof, reply.StatusCode, raw)) {
		return Result{}, ErrUnavailable
	}
	switch reply.StatusCode {
	case http.StatusNotFound:
		if scope.Jurisdiction == Global && len(raw) == 0 {
			return Result{}, ErrNotFound
		}
	case http.StatusForbidden:
		if len(raw) == 0 {
			return Result{}, ErrDenied
		}
	case http.StatusOK:
		var result Result
		if decode(raw, &result) && result.ValidFor(scope.Jurisdiction) &&
			!result.ObservedAt.Before(now.Add(-allowedClockSkew)) &&
			!result.ObservedAt.After(received.Add(allowedClockSkew)) {
			return result, nil
		}
	}
	return Result{}, ErrUnavailable
}
