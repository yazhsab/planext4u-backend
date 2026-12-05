package erasureassessment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type testMediaReader func(context.Context, Scope) (MediaResult, error)

func (f testMediaReader) AssessMedia(ctx context.Context, scope Scope) (MediaResult, error) {
	return f(ctx, scope)
}

func TestMediaAssessmentRequiresIndependentCountryScopedProof(t *testing.T) {
	key := bytes.Repeat([]byte{0x83}, 32)
	want := Scope{TenantID: "tenant-a", SubjectID: "private-subject", Jurisdiction: "IN"}
	calls := 0
	handler, err := NewMediaServer(testMediaReader(func(ctx context.Context, scope Scope) (MediaResult, error) {
		calls++
		if scope != want {
			return MediaResult{}, ErrDenied
		}
		return MediaResult{Jurisdiction: scope.Jurisdiction, ObservedAt: time.Now()}, nil
	}), key)
	if err != nil {
		t.Fatal(err)
	}
	makeRequest := func(scope Scope, proof func([]byte, []byte) string, issued time.Time) *http.Request {
		t.Helper()
		body, err := json.Marshal(assessmentRequest{Scope: scope, Nonce: strings.Repeat("ac", 16),
			Issued: issued.UnixMilli(), Deadline: issued.Add(lifetime).UnixMilli()})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, MediaPath, bytes.NewReader(body))
		req.Header.Set(signatureHeader, proof(key, body))
		return req
	}
	now := time.Now()
	global := want
	global.Jurisdiction = Global
	for _, req := range []*http.Request{
		makeRequest(global, mediaRequestProof, now),
		makeRequest(want, requestSignature, now),
		makeRequest(want, mediaRequestProof, now.Add(-time.Minute)),
		httptest.NewRequest(http.MethodPost, MediaPath, strings.NewReader(strings.Repeat("x", maxBody+1))),
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || calls != 0 || rec.Body.Len() != 0 {
			t.Fatalf("invalid request reached owner: status %d, calls %d", rec.Code, calls)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, makeRequest(want, mediaRequestProof, time.Now()))
	if rec.Code != http.StatusOK || calls != 1 || strings.Contains(rec.Body.String(), want.SubjectID) ||
		strings.Contains(rec.Body.String(), want.TenantID) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected signed owner response status %d, calls %d, response %s", rec.Code, calls, rec.Body)
	}
}

func TestMediaAssessmentClientRejectsReplayAndMalformedFacts(t *testing.T) {
	key := bytes.Repeat([]byte{0x83}, 32)
	scope := Scope{TenantID: "tenant-a", SubjectID: "private-subject", Jurisdiction: "IN"}
	first, err := json.Marshal(MediaResult{Jurisdiction: "IN", ObservedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	malformed, err := json.Marshal(MediaResult{Jurisdiction: "IN", ObservedAt: time.Now(),
		Inventory: MediaInventory{AssetRows: 1, Ready: 1},
		Storage:   MediaStorage{SampledRows: 1, Present: 1, ActiveRetention: 2, LegalHoldOn: 1}})
	if err != nil {
		t.Fatal(err)
	}
	var capturedProof string
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			capturedProof = mediaResponseProof(key, r.Header.Get(signatureHeader), http.StatusOK, first)
			w.Header().Set(signatureHeader, capturedProof)
			_, _ = w.Write(first)
		case 2:
			w.Header().Set(signatureHeader, capturedProof)
			_, _ = w.Write(first)
		default:
			w.Header().Set(signatureHeader, mediaResponseProof(key, r.Header.Get(signatureHeader), http.StatusOK, malformed))
			_, _ = w.Write(malformed)
		}
	}))
	defer server.Close()
	client, err := NewMediaClient(server.URL, key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	result, err := client.AssessMedia(t.Context(), scope)
	if err != nil || !result.ValidFor("IN") {
		t.Fatalf("valid result unavailable: %+v, %v", result, err)
	}
	for _, name := range []string{"captured response", "invalid signed counts"} {
		if result, err = client.AssessMedia(t.Context(), scope); !errors.Is(err, ErrUnavailable) || result != (MediaResult{}) {
			t.Fatalf("accepted %s: %+v, %v", name, result, err)
		}
	}
}

func TestSignedMediaAssessmentVersionStorageIsOptionalBoundedAndRedacted(t *testing.T) {
	key := bytes.Repeat([]byte{0x83}, 32)
	scope := Scope{TenantID: "tenant-a", SubjectID: "private-subject", Jurisdiction: "IN"}
	for _, tc := range []struct {
		name, versions string
		assetRows      int
		want           *MediaVersionStorage
		invalid        bool
	}{
		{name: "older owner", assetRows: 2},
		{name: "no samples", versions: `{"sampled_rows":0,"with_data":0,"markers_only":0,"observed_empty":0,"truncated":0,"unversioned":0,"unverified":0}`, want: &MediaVersionStorage{}},
		{name: "data and markers", assetRows: 2, versions: `{"sampled_rows":2,"with_data":1,"markers_only":1,"observed_empty":0,"truncated":0,"unversioned":0,"unverified":0}`, want: &MediaVersionStorage{SampledRows: 2, WithData: 1, MarkersOnly: 1}},
		{name: "incomplete reads", assetRows: 2, versions: `{"sampled_rows":2,"with_data":0,"markers_only":0,"observed_empty":0,"truncated":1,"unversioned":1,"unverified":0}`, want: &MediaVersionStorage{SampledRows: 2, Truncated: 1, Unversioned: 1}},
		{name: "missing category", assetRows: 1, versions: `{"sampled_rows":1,"with_data":0,"markers_only":0,"observed_empty":1,"truncated":0,"unversioned":0}`, invalid: true},
		{name: "raw key", assetRows: 1, versions: `{"sampled_rows":1,"with_data":0,"markers_only":0,"observed_empty":1,"truncated":0,"unversioned":0,"unverified":0,"key":"private-storage-key"}`, invalid: true},
		{name: "underfilled partition", assetRows: 1, versions: `{"sampled_rows":1,"with_data":0,"markers_only":0,"observed_empty":0,"truncated":0,"unversioned":0,"unverified":0}`, invalid: true},
		{name: "greater than inventory", assetRows: 1, versions: `{"sampled_rows":2,"with_data":0,"markers_only":0,"observed_empty":2,"truncated":0,"unversioned":0,"unverified":0}`, invalid: true},
		{name: "greater than bound", assetRows: 4, versions: `{"sampled_rows":3,"with_data":0,"markers_only":0,"observed_empty":0,"truncated":0,"unversioned":0,"unverified":3}`, invalid: true},
		{name: "negative count", assetRows: 2, versions: `{"sampled_rows":2,"with_data":-1,"markers_only":1,"observed_empty":2,"truncated":0,"unversioned":0,"unverified":0}`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := MediaResult{Jurisdiction: "IN", ObservedAt: time.Now(),
				Inventory: MediaInventory{AssetRows: tc.assetRows, Ready: tc.assetRows},
				Storage:   MediaStorage{SampledRows: tc.assetRows, Unverified: tc.assetRows}}
			body, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if tc.versions != "" {
				body = append(body[:len(body)-1], []byte(`,"version_storage":`+tc.versions+`}`)...)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(signatureHeader, mediaResponseProof(key, r.Header.Get(signatureHeader), http.StatusOK, body))
				_, _ = w.Write(body)
			}))
			defer server.Close()
			client, err := NewMediaClient(server.URL, key, true)
			if err != nil {
				t.Fatal(err)
			}
			defer client.CloseIdleConnections()
			observed, err := client.AssessMedia(t.Context(), scope)
			if tc.invalid {
				if !errors.Is(err, ErrUnavailable) || observed != (MediaResult{}) {
					t.Fatalf("accepted invalid signed result: %+v, %v", observed, err)
				}
				return
			}
			if err != nil || !observed.ValidFor("IN") || (observed.VersionStorage == nil) != (tc.want == nil) ||
				tc.want != nil && *tc.want != *observed.VersionStorage {
				t.Fatalf("unexpected signed result: %+v, %v", observed, err)
			}
		})
	}
}

func TestSignedProcessedMediaVersionNamespaceRejectsUnboundedAndUnredactedFacts(t *testing.T) {
	key := bytes.Repeat([]byte{0x49}, 32)
	scope := Scope{TenantID: "tenant-a", SubjectID: "private-subject", Jurisdiction: "IN"}
	valid := `"version_namespace":{"sampled_rows":2,"complete":1,"truncated":0,"unversioned":0,"unavailable":1,"original_data":1,"recorded_derivative_data":1,"additional_derivative_data":1,"delete_markers":1,"unexpected_paths":0}`
	for _, tc := range []struct {
		name, namespace string
		valid           bool
	}{
		{"optional on old owner", "", true},
		{"overlapping classified counts", valid, true},
		{"classified unavailable row", strings.Replace(valid, `"original_data":1`, `"original_data":2`, 1), false},
		{"underfilled partition", strings.Replace(valid, `"unavailable":1`, `"unavailable":0`, 1), false},
		{"missing count", strings.Replace(valid, `,"unexpected_paths":0`, "", 1), false},
		{"private key", strings.Replace(valid, `"unexpected_paths":0`, `"unexpected_paths":0,"object_key":"private-key"`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(MediaResult{Jurisdiction: "IN", ObservedAt: time.Now(),
				Inventory: MediaInventory{AssetRows: 2, Ready: 2}, Storage: MediaStorage{SampledRows: 2, Unverified: 2}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.namespace != "" {
				body = append(body[:len(body)-1], []byte(","+tc.namespace+"}")...)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(signatureHeader, mediaResponseProof(key, r.Header.Get(signatureHeader), http.StatusOK, body))
				_, _ = w.Write(body)
			}))
			defer server.Close()
			client, err := NewMediaClient(server.URL, key, true)
			if err != nil {
				t.Fatal(err)
			}
			defer client.CloseIdleConnections()
			observed, err := client.AssessMedia(t.Context(), scope)
			if !tc.valid {
				if !errors.Is(err, ErrUnavailable) || observed != (MediaResult{}) {
					t.Fatalf("accepted invalid processed version facts: %v", err)
				}
				return
			}
			if err != nil || (observed.VersionNamespace != nil) != (tc.namespace != "") ||
				observed.VersionNamespace != nil && observed.VersionNamespace.AdditionalDerivativeData != 1 {
				t.Fatalf("unexpected processed version facts: %+v, %v", observed.VersionNamespace, err)
			}
		})
	}
}
