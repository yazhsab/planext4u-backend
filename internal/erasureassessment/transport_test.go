package erasureassessment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type readerFunc func(context.Context, Scope) (Result, error)

func (f readerFunc) Assess(ctx context.Context, scope Scope) (Result, error) { return f(ctx, scope) }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestErasureProofBindsScopePurposeAndResponseToFreshRequest(t *testing.T) {
	key := []byte("synthetic-erasure-assessment-proof-key")
	scope := Scope{TenantID: "tenant-a", SubjectID: "subject-a", Jurisdiction: "IN"}
	calls := 0
	handler, err := NewServer(readerFunc(func(_ context.Context, got Scope) (Result, error) {
		calls++
		if got != scope {
			t.Fatalf("wrong scope reached the source: %+v", got)
		}
		return Result{Jurisdiction: "IN", ObservedAt: time.Now().UTC(), Fields: []FieldEvidence{
			{FieldID: SessionHistoryField, Blockers: []string{}},
		}}, nil
	}), key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	request := assessmentRequest{Scope: scope, Nonce: "102030405060708090a0b0c0d0e0f001",
		Issued: now.UnixMilli(), Deadline: now.Add(lifetime).UnixMilli()}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Replace(body, []byte("subject-a"), []byte("subject-b"), 1)
	expired := request
	expired.Issued = now.Add(-5 * time.Second).UnixMilli()
	expired.Deadline = now.Add(-3 * time.Second).UnixMilli()
	expiredBody, err := json.Marshal(expired)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []struct {
		name  string
		body  []byte
		proof string
	}{
		{"different subject", changed, requestSignature(key, body)},
		{"different service purpose", body, sign(key, "p4u-current-session-request-v1", "POST\n"+Path, body)},
		{"expired deadline", expiredBody, requestSignature(key, expiredBody)},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, Path, bytes.NewReader(invalid.body))
			req.Header.Set(signatureHeader, invalid.proof)
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			if res.Code != http.StatusUnauthorized || calls != 0 {
				t.Fatal("unauthenticated proof reached the owner", res.Code, calls)
			}
		})
	}

	client, err := NewClient("https://identity.internal", key, false)
	if err != nil {
		t.Fatal(err)
	}
	var captured *httptest.ResponseRecorder
	client.hc.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if captured == nil {
			captured = httptest.NewRecorder()
			handler.ServeHTTP(captured, req)
		}
		response := captured.Result()
		response.Body = io.NopCloser(bytes.NewReader(captured.Body.Bytes()))
		return response, nil
	})
	if _, err = client.Assess(t.Context(), scope); err != nil {
		t.Fatal("fresh response failed", err)
	}
	if _, err = client.Assess(t.Context(), scope); !errors.Is(err, ErrUnavailable) {
		t.Fatal("captured response authorized a new request", err)
	}
}
