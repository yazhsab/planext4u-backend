package sessionauthority

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"
)

type ClientOptions struct {
	BaseURL     string
	Key         []byte
	Development bool
	Transport   http.RoundTripper
	Now         func() time.Time
}
type Client struct {
	base *url.URL
	key  []byte
	http *http.Client
	now  func() time.Time
}

func ValidateURL(raw string, development bool) (*url.URL, error) {
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.Scheme != "https" && !(development && u.Scheme == "http") {
		return nil, ErrInvalid
	}
	return u, nil
}
func NewClient(o ClientOptions) (*Client, error) {
	base, e := ValidateURL(o.BaseURL, o.Development)
	if e != nil || !keyValid(o.Key) {
		return nil, ErrInvalid
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	transport := o.Transport
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil
		t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		t.ResponseHeaderTimeout = time.Second
		t.MaxResponseHeaderBytes = MaxBody
		t.MaxConnsPerHost = 64
		t.MaxIdleConnsPerHost = 16
		transport = t
	}
	return &Client{base: base, key: append([]byte(nil), o.Key...), now: o.Now, http: &http.Client{Transport: transport, Timeout: Lifetime, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (c *Client) CloseIdleConnections() { c.http.CloseIdleConnections() }
func (c *Client) Check(ctx context.Context, s Scope) (Decision, error) {
	if !s.Valid() {
		return Decision{}, ErrDenied
	}
	return c.perform(ctx, "CHECK", s)
}
func (c *Client) Ready(ctx context.Context) error { _, e := c.perform(ctx, "READY", Scope{}); return e }
func (c *Client) perform(ctx context.Context, kind string, scope Scope) (Decision, error) {
	if ctx == nil {
		return Decision{}, ErrUnavailable
	}
	r, e := newRequest(kind, scope, c.now())
	if e != nil {
		return Decision{}, e
	}
	body, _ := json.Marshal(r)
	signature := requestSignature(c.key, body)
	u := *c.base
	u.Path = Path
	request, e := http.NewRequestWithContext(ctx, "POST", u.String(), bytes.NewReader(body))
	if e != nil {
		return Decision{}, ErrUnavailable
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Cache-Control", "no-store")
	request.Header.Set(SignatureHeader, signature)
	reply, e := c.http.Do(request)
	if e != nil {
		return Decision{}, ErrUnavailable
	}
	defer reply.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(reply.Body, MaxBody+1))
	if e != nil || len(raw) > MaxBody || len(reply.Header.Values(SignatureHeader)) != 1 || !hmac.Equal([]byte(reply.Header.Get(SignatureHeader)), []byte(responseSignature(c.key, signature, reply.StatusCode, raw))) {
		return Decision{}, ErrUnavailable
	}
	var value response
	now := c.now()
	if !decode(raw, &value) || !fresh(r, now) || value.Version != Version || value.Kind != kind || value.Nonce != r.Nonce || value.Decision.Scope != scope || value.Observed < r.Issued-time.Second.Milliseconds() || value.Observed > now.Add(time.Second).UnixMilli() || value.Decision.ValidUntil.After(time.UnixMilli(r.Deadline)) || !now.Before(value.Decision.ValidUntil) {
		return Decision{}, ErrUnavailable
	}
	if reply.StatusCode != http.StatusOK {
		return Decision{}, ErrUnavailable
	}
	if kind == "READY" {
		if value.State != "READY" || value.Decision.Allowed || len(value.Decision.Roles) != 0 {
			return Decision{}, ErrUnavailable
		}
		return value.Decision, nil
	}
	if value.State != "CURRENT" {
		return Decision{}, ErrUnavailable
	}
	if !value.Decision.Allowed {
		if len(value.Decision.Roles) != 0 {
			return Decision{}, ErrUnavailable
		}
		return Decision{}, ErrDenied
	}
	if !RolesValid(value.Decision.Roles) {
		return Decision{}, ErrUnavailable
	}
	value.Decision.Roles = append([]string(nil), value.Decision.Roles...)
	return value.Decision, nil
}
