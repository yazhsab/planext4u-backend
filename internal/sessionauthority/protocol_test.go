package sessionauthority

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var syntheticKey = []byte("synthetic-current-session-protocol-key-32")
var syntheticScope = Scope{TenantID: "tenant-synthetic", SubjectID: "subject-synthetic", SessionID: "session-synthetic", Country: "IN"}

type testReader struct {
	check func(context.Context, Scope) (Decision, error)
	ready func(context.Context) error
	calls atomic.Int64
}

func (r *testReader) Check(ctx context.Context, s Scope) (Decision, error) {
	r.calls.Add(1)
	if r.check != nil {
		return r.check(ctx, s)
	}
	return Decision{Scope: s, Allowed: true, Roles: []string{"CUSTOMER", "VENDOR"}, ValidUntil: time.Now().Add(time.Hour)}, nil
}
func (r *testReader) Ready(ctx context.Context) error {
	if r.ready != nil {
		return r.ready(ctx)
	}
	return nil
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestCurrentSessionProtocolFreshScopeNonceAndNoPrivatePayload(t *testing.T) {
	r := &testReader{}
	handler, _ := NewServer(r, syntheticKey, time.Now)
	server := httptest.NewTLSServer(handler)
	defer server.Close()
	client, e := NewClient(ClientOptions{BaseURL: server.URL, Key: syntheticKey, Transport: server.Client().Transport})
	if e != nil {
		t.Fatal(e)
	}
	defer client.CloseIdleConnections()
	for range 2 {
		value, e := client.Check(context.Background(), syntheticScope)
		if e != nil || !value.Allowed || len(value.Roles) != 2 || value.Scope != syntheticScope || time.Until(value.ValidUntil) > Lifetime {
			t.Fatal(value, e)
		}
	}
	if r.calls.Load() != 2 {
		t.Fatal("decision was cached")
	}
	if e = client.Ready(context.Background()); e != nil {
		t.Fatal(e)
	}
	for _, kind := range []string{"CHECK", "READY"} {
		req, e := newRequest(kind, syntheticScope, time.Now())
		if e != nil {
			t.Fatal(e)
		}
		body, _ := json.Marshal(req)
		for _, private := range []string{"Authorization", "Bearer", "device", "provider", "profile", "email", "phone"} {
			if bytes.Contains(body, []byte(private)) {
				t.Fatal("private authority field", private)
			}
		}
	}
}
func TestCurrentSessionProtocolDenialOutageAndReadiness(t *testing.T) {
	for _, want := range []error{ErrDenied, errors.New("private database connection")} {
		r := &testReader{check: func(context.Context, Scope) (Decision, error) { return Decision{}, want }, ready: func(context.Context) error { return want }}
		h, _ := NewServer(r, syntheticKey, time.Now)
		s := httptest.NewServer(h)
		client, _ := NewClient(ClientOptions{BaseURL: s.URL, Key: syntheticKey, Development: true})
		_, e := client.Check(context.Background(), syntheticScope)
		if errors.Is(want, ErrDenied) && !errors.Is(e, ErrDenied) || !errors.Is(want, ErrDenied) && !errors.Is(e, ErrUnavailable) {
			t.Fatal(e)
		}
		if e = client.Ready(context.Background()); !errors.Is(e, ErrUnavailable) {
			t.Fatal("unready source reported READY", e)
		}
		client.CloseIdleConnections()
		s.Close()
	}
}
func TestCurrentSessionProtocolRejectsCapturedResponsesWrongScopesStatusAndDelays(t *testing.T) {
	for _, kind := range []string{"replay", "wrong-scope", "status", "request-as-response", "oversize", "late", "unknown-field", "wrong-role"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Now()
			var tick atomic.Int64
			tick.Store(now.UnixMilli())
			clock := func() time.Time { return time.UnixMilli(tick.Load()) }
			calls := 0
			var captured []byte
			var signature string
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(req.Body)
				var in request
				if !decode(raw, &in) {
					t.Fatal("invalid generated request")
				}
				if calls == 0 || kind != "replay" {
					value := response{Version: Version, Kind: in.Kind, Nonce: in.Nonce, Observed: clock().UnixMilli(), State: "CURRENT", Decision: Decision{Scope: in.Scope, Allowed: true, Roles: []string{"CUSTOMER"}, ValidUntil: time.UnixMilli(in.Deadline)}}
					if kind == "wrong-scope" {
						value.Decision.Scope.SubjectID = "other-subject"
					}
					if kind == "wrong-role" {
						value.Decision.Roles = []string{"SUPER_ADMIN"}
					}
					captured, _ = json.Marshal(value)
					if kind == "unknown-field" {
						captured = append(captured[:len(captured)-1], []byte(`,"email":"private@example.invalid"}`)...)
					}
					if kind == "oversize" {
						captured = bytes.Repeat([]byte("x"), MaxBody+1)
					}
					signature = responseSignature(syntheticKey, req.Header.Get(SignatureHeader), 200, captured)
					if kind == "request-as-response" {
						signature = req.Header.Get(SignatureHeader)
					}
				}
				calls++
				if kind == "late" {
					tick.Add(Lifetime.Milliseconds())
				}
				status := 200
				if kind == "status" {
					status = 503
				}
				return &http.Response{StatusCode: status, Header: http.Header{SignatureHeader: []string{signature}}, Body: io.NopCloser(bytes.NewReader(captured))}, nil
			})
			c, _ := NewClient(ClientOptions{BaseURL: "https://identity.example.invalid", Key: syntheticKey, Transport: transport, Now: clock})
			if kind == "replay" {
				if _, e := c.Check(context.Background(), syntheticScope); e != nil {
					t.Fatal(e)
				}
			}
			if _, e := c.Check(context.Background(), syntheticScope); !errors.Is(e, ErrUnavailable) {
				t.Fatal("unsafe response accepted", kind, e)
			}
		})
	}
}
func TestCurrentSessionServerRejectsForgedStaleAndUnscopedRequestsBeforeReader(t *testing.T) {
	reader := &testReader{}
	h, _ := NewServer(reader, syntheticKey, time.Now)
	for _, kind := range []string{"missing-signature", "tampered", "expired", "future", "unknown-field", "bad-scope", "oversize", "query", "path", "overflow", "duplicate-signature"} {
		t.Run(kind, func(t *testing.T) {
			in, _ := newRequest("CHECK", syntheticScope, time.Now())
			switch kind {
			case "expired":
				in.Issued -= 3000
				in.Deadline -= 3000
			case "future":
				in.Issued += 2000
				in.Deadline += 2000
			case "bad-scope":
				in.Scope.Country = "IND"
			case "overflow":
				in.Issued = -9223372036854775808
				in.Deadline = 9223372036854775807
			}
			body, _ := json.Marshal(in)
			if kind == "unknown-field" {
				body = append(body[:len(body)-1], []byte(`,"provider_token":"not-accepted"}`)...)
			}
			if kind == "oversize" {
				body = bytes.Repeat([]byte("a"), MaxBody+1)
			}
			sig := requestSignature(syntheticKey, body)
			if kind == "missing-signature" {
				sig = ""
			}
			if kind == "tampered" {
				body = append(body, ' ')
			}
			path := Path
			if kind == "query" {
				path += "?country=NG"
			}
			if kind == "path" {
				path += "/other"
			}
			req := httptest.NewRequest("POST", path, bytes.NewReader(body))
			req.Header.Set(SignatureHeader, sig)
			if kind == "duplicate-signature" {
				req.Header.Add(SignatureHeader, sig)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != 401 && w.Code != 404 {
				t.Fatal(w.Code)
			}
		})
	}
	if reader.calls.Load() != 0 {
		t.Fatal("invalid request reached private source")
	}
}
func TestCurrentSessionRuntimeKeysURLAndRedirectsAreBounded(t *testing.T) {
	for _, raw := range []string{"http://identity.example", "https://user:password@identity.example", "https://identity.example/", "https://identity.example/path", "https://identity.example?query=secret", "https://identity.example#fragment"} {
		if _, e := ValidateURL(raw, false); e == nil {
			t.Fatal("unsafe source URL", raw)
		}
	}
	if _, e := ValidateURL("http://identity:8083", true); e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "key")
	if e := os.WriteFile(p, syntheticKey, 0600); e != nil {
		t.Fatal(e)
	}
	key, e := ReadKey(p)
	if e != nil || !bytes.Equal(key, syntheticKey) {
		t.Fatal(e)
	}
	if e = os.Chmod(p, 0644); e != nil {
		t.Fatal(e)
	}
	if _, e = ReadKey(p); e == nil {
		t.Fatal("world-readable key accepted")
	}
	link := filepath.Join(dir, "symlink")
	if e = os.Symlink(p, link); e != nil {
		t.Fatal(e)
	}
	if _, e = ReadKey(link); e == nil {
		t.Fatal("symlink key accepted")
	}
	var outside atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { outside.Add(1) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(307)
	}))
	defer redirect.Close()
	client, _ := NewClient(ClientOptions{BaseURL: redirect.URL, Key: syntheticKey, Development: true})
	if _, e = client.Check(context.Background(), syntheticScope); !errors.Is(e, ErrUnavailable) || outside.Load() != 0 {
		t.Fatal("authority redirected secret request", e)
	}
	if strings.Contains(ErrUnavailable.Error(), "key") {
		t.Fatal("unexpected private error")
	}
}
