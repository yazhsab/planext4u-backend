package accountexportsources

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"errors"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRegistryIsExplicitDeepCopiedAndBounded(t *testing.T) {
	seen := map[string]bool{}
	for _, group := range Groups() {
		for _, d := range Registry(group) {
			if seen[d.ID] || !strings.HasPrefix(d.ID, group+".") || (d.Scope != "tenant-account" && d.Scope != "tenant-country-account") || d.SchemaVersion != "1" || len(d.Fields) == 0 || len(d.ExcludedFields) == 0 {
				t.Fatalf("invalid dataset %s", d.ID)
			}
			seen[d.ID] = true
			if d.Membership != "creation-cutoff" && d.Membership != "current-retained-state" {
				t.Fatal(d.Membership)
			}
			fields := map[string]bool{}
			for _, f := range d.Fields {
				if fields[f.Name] || f.Name == "provider_payload" || f.Name == "token_ciphertext" || f.Name == "checkout_snapshot" {
					t.Fatal("unsafe registry field", d.ID, f.Name)
				}
				fields[f.Name] = true
			}
			d.Fields[0].Name = "mutated"
			d.ExcludedFields[0].Name = "mutated"
		}
		again := Registry(group)
		if again[0].Fields[0].Name == "mutated" || again[0].ExcludedFields[0].Name == "mutated" {
			t.Fatal("registry leaked mutable manifest")
		}
	}
	if len(seen) < 79 || len(seen) > 120 {
		t.Fatal("registry size", len(seen))
	}
}
func TestCursorIsOpaqueAuthenticatedAndPurposeBound(t *testing.T) {
	block, _ := aes.NewCipher(bytes.Repeat([]byte{3}, 32))
	aead, _ := cipher.NewGCM(block)
	s := &Source{group: "transaction", aead: aead}
	value := cursor{Version: 1, Scope: ae.Scope{TenantID: "tenant-private", Country: "IN", SubjectID: "subject-private"}, JobID: "job", Dataset: "transaction.orders", Cutoff: time.Now().UTC().Format(time.RFC3339Nano), At: time.Now().UTC(), Key: "private-record-id"}
	token, err := s.sealCursor(value)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(token, value.Scope.SubjectID) || strings.Contains(token, value.Key) {
		t.Fatal("cursor exposed scope")
	}
	var decoded cursor
	if err = s.openCursor(token, &decoded); err != nil || decoded.Key != value.Key || decoded.Scope != value.Scope {
		t.Fatal("cursor mismatch", err)
	}
	s.group = "support"
	if err = s.openCursor(token, &decoded); !errors.Is(err, ae.ErrInvalid) {
		t.Fatal("cross-purpose cursor", err)
	}
	s.group = "transaction"
	if err = s.openCursor(token[:len(token)-2]+"zz", &decoded); !errors.Is(err, ae.ErrInvalid) {
		t.Fatal("changed cursor", err)
	}
}

type fakeSource struct {
	actor ae.Actor
	calls int
	err   error
}

func (f *fakeSource) Ready(context.Context) error { return nil }
func (f *fakeSource) Datasets() []ae.Dataset      { return Registry("support") }
func (f *fakeSource) Page(_ context.Context, a ae.Actor, r ae.SourceRequest) (ae.SourcePage, error) {
	f.calls++
	f.actor = a
	return ae.SourcePage{Dataset: r.Dataset, SchemaVersion: "1", CutoffAt: r.CutoffAt, ObservedAt: r.CutoffAt, Records: []json.RawMessage{}, Complete: true}, f.err
}

type fakeVerifier struct{ err error }

func (v fakeVerifier) Verify(_ context.Context, token string) (gateway.Principal, error) {
	if token != "valid" || v.err != nil {
		return gateway.Principal{}, ae.ErrAuthRequired
	}
	return gateway.Principal{Subject: "owner", SessionID: "current-session", TenantID: "tenant", Country: "IN"}, nil
}
func TestHTTPUsesVerifiedOwnerAndRejectsUnboundedOrUnknownScope(t *testing.T) {
	source := &fakeSource{}
	handler, err := NewHandler(source, "support", fakeVerifier{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query, token string
		want         int
	}{{"job_id=00000000-0000-0000-0000-000000000001&cutoff_at=2026-01-01T00:00:00Z&limit=100", "valid", 200}, {"job_id=job&cutoff_at=2026-01-01T00:00:00Z&limit=101", "valid", 400}, {"job_id=job&cutoff_at=2026-01-01T00:00:00Z&limit=1&owner=other", "valid", 400}, {"job_id=job&cutoff_at=2026-01-01T00:00:00Z&limit=1&limit=2", "valid", 400}, {"job_id=job&cutoff_at=2026-01-01T00:00:00Z&limit=1", "invalid", 401}} {
		r := httptest.NewRequest("GET", "/v1/export-sources/support/support.tickets?"+tc.query, nil)
		r.Header.Set("Authorization", "Bearer "+tc.token)
		r.Header.Set("X-Planext4u-Subject", "forged-owner")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("got %d want %d", w.Code, tc.want)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("response cached")
		}
	}
	if source.calls != 1 || source.actor.SubjectID != "owner" || len(source.actor.Roles) != 0 {
		t.Fatal("trusted owner was not used or historical role was required")
	}
	source.err = errors.New("private SQL detail")
	r := httptest.NewRequest(http.MethodGet, "/v1/export-sources/support/support.tickets?job_id=job&cutoff_at=2026-01-01T00:00:00Z&limit=1", nil)
	r.Header.Set("Authorization", "Bearer valid")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 503 || strings.Contains(w.Body.String(), "private SQL") {
		t.Fatal("dependency error leaked", w.Code)
	}
}
func TestDisabledRuntimeNeedsNoNewDatabaseOrKey(t *testing.T) {
	r, err := Configure(nil, Options{Group: "support"}, func(string) (string, bool) { return "", false })
	if err != nil || r.Enabled() || r.Ready(context.Background()) != nil {
		t.Fatal("legacy disabled source changed readiness", err)
	}
	r, err = Configure(nil, Options{Group: "support"}, func(k string) (string, bool) { return "true", k == "ACCOUNT_EXPORT_SOURCES_ENABLED" })
	if err == nil || r != nil {
		t.Fatal("enabled source accepted missing keys")
	}
}

func TestRecordsRejectUnexpectedPrivateFieldsAndWrongScalarTypes(t *testing.T) {
	d := ae.Dataset{Fields: []ae.Field{{Name: "amount_minor", Type: "integer"}, {Name: "asset_ids", Type: "string-array"}}}
	for _, value := range []string{`{"amount_minor":"100","asset_ids":[]}`, `{"amount_minor":1.5,"asset_ids":[]}`, `{"amount_minor":100,"asset_ids":[null]}`, `{"amount_minor":100,"asset_ids":[{"private_proof":"secret"}]}`, `{"amount_minor":100,"asset_ids":[],"provider_token":"secret"}`} {
		if err := validateRecord(d, json.RawMessage(value)); err == nil {
			t.Fatal("unsafe source record accepted")
		}
	}
	if err := validateRecord(d, json.RawMessage(`{"amount_minor":-100,"asset_ids":["opaque-asset"]}`)); err != nil {
		t.Fatal("valid signed financial history rejected", err)
	}
}

func TestConfigFilesRejectSymlinkAndUnprotectedCursorSecret(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "cursor-key")
	if err := os.WriteFile(key, bytes.Repeat([]byte{6}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfigFile(key, 128, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfigFile(key, 128, true); err == nil {
		t.Fatal("publicly readable cursor secret accepted")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(key, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfigFile(link, 128, false); err == nil {
		t.Fatal("symlink configuration accepted")
	}
}

func TestGatewayPreservesSourceAuthSizeAndOutageFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{{401, "AUTH_REQUIRED"}, {413, "SOURCE_PAGE_TOO_LARGE"}, {503, "SOURCE_UNAVAILABLE"}} {
		t.Run(tc.code, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { sourceProblem(w, tc.status, tc.code) }))
			defer upstream.Close()
			origin, _ := url.Parse(upstream.URL)
			proxy, err := gateway.NewHandler(gateway.DefaultConfig(origin), fakeVerifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer proxy.CloseIdleConnections()
			request := httptest.NewRequest(http.MethodGet, "/v1/export-sources/support/support.tickets", nil)
			request.Header.Set("Authorization", "Bearer valid")
			response := httptest.NewRecorder()
			proxy.ServeHTTP(response, request)
			if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.code) || strings.Contains(response.Body.String(), "UPSTREAM_RESPONSE_INVALID") {
				t.Fatal("gateway changed source failure semantics", response.Code)
			}
			var value struct {
				Error struct {
					Message     string         `json:"message"`
					Details     map[string]any `json:"details"`
					FieldErrors []any          `json:"field_errors"`
				} `json:"error"`
			}
			if err = json.Unmarshal(response.Body.Bytes(), &value); err != nil || value.Error.Message == "" || value.Error.Details == nil || value.Error.FieldErrors == nil {
				t.Fatal("source failure is not the standard error envelope")
			}
		})
	}
}
