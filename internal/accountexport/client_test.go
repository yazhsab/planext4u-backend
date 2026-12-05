package accountexport

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testDataset() Dataset {
	return Dataset{ID: "identity.profile", Scope: "tenant-account", SchemaVersion: "1", Membership: "current-retained-state", Fields: []Field{{Name: "display_name", Type: "string"}}, ExcludedFields: []ExcludedField{{Name: "provider_subject", Reason: "credential identifier"}}}
}
func TestHTTPBrokerConfinesCredentialsAndRejectsRedirects(t *testing.T) {
	a := Actor{Scope: Scope{TenantID: "tenant", Country: "IN", SubjectID: "owner"}, SessionID: "session"}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer actual" {
			t.Error("credential mismatch")
		}
		if r.URL.Path == "/v1/export-sources/identity/authority" {
			_ = json.NewEncoder(w).Encode(a)
			return
		}
		http.Redirect(w, r, "http://outside.invalid/collect", 302)
	}))
	defer srv.Close()
	b, e := NewHTTPBroker(srv.URL, map[string][]Dataset{"identity": {testDataset()}}, true)
	if e != nil {
		t.Fatal(e)
	}
	got, e := b.Authorize(context.Background(), "actual")
	if e != nil || !sameActor(got, a) {
		t.Fatal(got, e)
	}
	_, e = b.Page(context.Background(), "actual", SourceRequest{JobID: "id", Dataset: "identity.profile", CutoffAt: time.Now()})
	if !errors.Is(e, ErrUnavailable) || calls != 2 {
		t.Fatal(calls, e)
	}
	if _, e = NewHTTPBroker(srv.URL, map[string][]Dataset{"identity": {testDataset()}}, false); e == nil {
		t.Fatal("nondevelopment HTTP accepted")
	}
	if _, e = NewHTTPBroker("https://a.invalid/path?target=https://other.invalid", map[string][]Dataset{"identity": {testDataset()}}, false); e == nil {
		t.Fatal("origin path accepted")
	}
}
func TestSourcePageRequiresExactManifestAndProgress(t *testing.T) {
	d := testDataset()
	now := time.Now().UTC()
	p := SourcePage{Dataset: d.ID, SchemaVersion: d.SchemaVersion, CutoffAt: now, ObservedAt: now, Records: []json.RawMessage{json.RawMessage(`{"display_name":"Own name"}`)}, Complete: true}
	if e := validatePage(d, now, datasetState{}, p); e != nil {
		t.Fatal(e)
	}
	p.Records = []json.RawMessage{json.RawMessage(`{"display_name":"Own name","provider_subject":"secret"}`)}
	if e := validatePage(d, now, datasetState{}, p); e == nil {
		t.Fatal("undeclared sensitive field accepted")
	}
	p.Records = []json.RawMessage{}
	p.Complete = false
	p.NextCursor = "repeat"
	if e := validatePage(d, now, datasetState{Cursor: "repeat"}, p); e == nil {
		t.Fatal("cyclic page accepted")
	}
}

func TestHTTPBrokerPreservesAuthOversizeAndOutageMeaning(t *testing.T) {
	for _, tc := range []struct {
		status   int
		expected error
	}{{401, ErrAuthRequired}, {403, ErrAuthRequired}, {413, ErrTooLarge}, {503, ErrUnavailable}, {404, ErrUnavailable}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":{"code":"SOURCE_UNAVAILABLE","message":"Source unavailable"}}`))
			}))
			defer srv.Close()
			b, e := NewHTTPBroker(srv.URL, map[string][]Dataset{"identity": {testDataset()}}, true)
			if e != nil {
				t.Fatal(e)
			}
			_, e = b.Page(context.Background(), "actual", SourceRequest{Dataset: "identity.profile", CutoffAt: time.Now()})
			if !errors.Is(e, tc.expected) {
				t.Fatal(tc.status, e)
			}
		})
	}
}
