//go:build integration

package media_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func TestPostgresDeliverySignatureOriginalThroughMediaHTTP(t *testing.T) {
	const databaseEnv = "MEDIA_SIGNATURE_ORIGINAL_HTTP_DATABASE_TEST_URL"
	if raw := os.Getenv(databaseEnv); raw != "" {
		parsed, err := url.Parse(raw)
		if err != nil || (parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "localhost") || !strings.HasPrefix(parsed.Path, "/p4u_authority_") {
			t.Fatal("delivery signature HTTP acceptance requires a disposable local authority database")
		}
	}
	ctx, root := integrationfixture.Database(t, databaseEnv)
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_runtime")
	repo, err := media.NewPostgresRepository(runtime)
	if err != nil || repo.SignatureOriginalAuthorityReady(ctx) != nil {
		t.Fatal("signature original schema is unavailable", err)
	}
	tenant, rider, task := uuid.New(), uuid.NewString(), uuid.NewString()
	binding := media.SignatureOriginalBinding{GenerationID: uuid.New(), TenantID: tenant, Country: "IN",
		Partition: "aws", AccountID: "123456789012", Region: "ap-south-1", Bucket: "p4u-bound-signature-fixture",
		KeyPrefix: "tenants/" + tenant.String() + "/owners/"}
	fingerprint, err := binding.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("synthetic pinned signature bytes")
	digest := sha256.Sum256(data)
	request := media.PresignRequest{Purpose: media.PurposeDeliverySignature, ResourceID: task,
		ContentType: "image/png", SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:])}
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var scans atomic.Int32
	const token = "isolated-fixture-scan-token"
	scannerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, err := io.ReadAll(io.LimitReader(r.Body, 1024))
		if err != nil || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+token ||
			r.Header.Get("Content-Type") != "application/octet-stream" || !bytes.Equal(got, data) {
			t.Error("scanner did not receive the authenticated exact version bytes")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch scans.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			_, _ = io.WriteString(w, `{"clean":true,"reason_code":""}`)
		case 3:
			_, _ = io.WriteString(w, `{"clean":false,"reason_code":"MALWARE_DETECTED"}`)
		default:
			t.Error("an exact completion retry unexpectedly scanned again")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(scannerServer.Close)
	endpoint, err := url.Parse(scannerServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	byteScanner, err := media.NewHTTPMalwareScanner(endpoint, &http.Client{Timeout: time.Second}, token)
	if err != nil {
		t.Fatal(err)
	}
	legacy := &signatureOriginalLegacyFixture{t: t, metadata: media.ObjectMetadata{ContentType: request.ContentType, SizeBytes: request.SizeBytes, SHA256: request.SHA256}}
	databaseClock := func() time.Time {
		t.Helper()
		var stamp time.Time
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		return stamp.UTC()
	}
	newServiceWithClock := func(clock func() time.Time) *media.Service {
		t.Helper()
		service, err := media.NewService(repo, legacy, legacy, legacy, 5*time.Minute, clock)
		if err != nil {
			t.Fatal(err)
		}
		return service
	}
	newService := func() *media.Service { return newServiceWithClock(databaseClock) }
	newHandler := func(service *media.Service) http.Handler {
		t.Helper()
		handler, err := media.NewHandler(service)
		if err != nil {
			t.Fatal(err)
		}
		return handler
	}
	call := func(handler http.Handler, method, path, owner, country string, body []byte, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
		r.Header.Set("X-Planext4u-Tenant", tenant.String())
		r.Header.Set("X-Planext4u-Country", country)
		r.Header.Set("X-Planext4u-Subject", owner)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("media response %s %s status=%d want=%d body=%s", method, path, w.Code, status, w.Body.String())
		}
		return w
	}
	presign := func(handler http.Handler, country, host string) media.UploadGrant {
		t.Helper()
		w := call(handler, http.MethodPost, "/v1/media/uploads", rider, country, payload, http.StatusCreated)
		var grant media.UploadGrant
		if err := json.Unmarshal(w.Body.Bytes(), &grant); err != nil || !strings.HasPrefix(grant.UploadURL, "https://"+host+"/") || grant.Asset.ResourceID != task || grant.Asset.Version != 1 {
			t.Fatal("media returned the wrong scoped upload grant", err)
		}
		return grant
	}
	complete := func(handler http.Handler, id, owner, country string, status int) *httptest.ResponseRecorder {
		t.Helper()
		return call(handler, http.MethodPost, "/v1/media/"+id+"/complete", owner, country, nil, status)
	}
	assertAsset := func(w *httptest.ResponseRecorder, state media.State, version int64, reason string) {
		t.Helper()
		var asset media.Asset
		if err := json.Unmarshal(w.Body.Bytes(), &asset); err != nil || asset.State != state || asset.Version != version || asset.RejectedCode != reason ||
			strings.Contains(w.Body.String(), "provider_version_id") || strings.Contains(w.Body.String(), "namespace_id") {
			t.Fatalf("unexpected asset response state=%q revision=%d reason=%q err=%v", asset.State, asset.Version, asset.RejectedCode, err)
		}
	}

	withoutBinding := newHandler(newService())
	legacyGrant := presign(withoutBinding, "IN", "legacy.example.test")
	if _, err := root.Exec(ctx, `INSERT INTO media.delivery_signature_storage_namespaces(id,tenant_id,country,descriptor_sha256) VALUES($1,$2,'IN',$3)`, binding.GenerationID, tenant, fingerprint); err != nil {
		t.Fatal(err)
	}
	if err := repo.SignatureOriginalReady(ctx, binding); err != nil {
		t.Fatal(err)
	}
	wrongBinding := binding
	wrongBinding.Bucket = "p4u-wrong-binding-fixture"
	if err := repo.SignatureOriginalReady(ctx, wrongBinding); err == nil {
		t.Fatal("wrong provider descriptor passed owner readiness")
	}
	assertAsset(complete(withoutBinding, legacyGrant.Asset.ID, rider, "IN", http.StatusOK), media.StateReady, 3, "")
	call(withoutBinding, http.MethodPost, "/v1/media/uploads", rider, "IN", payload, http.StatusServiceUnavailable)
	_ = presign(withoutBinding, "NG", "legacy.example.test")

	store := &signatureOriginalHTTPStorage{t: t, binding: binding, data: data, metadata: legacy.metadata}
	service := newService()
	if err := service.SetSignatureOriginalStorage(store, byteScanner); err != nil {
		t.Fatal(err)
	}
	handler := newHandler(service)
	grant := presign(handler, "IN", "bound.example.test")
	complete(withoutBinding, grant.Asset.ID, rider, "IN", http.StatusServiceUnavailable)
	complete(handler, grant.Asset.ID, uuid.NewString(), "IN", http.StatusNotFound)
	complete(handler, grant.Asset.ID, rider, "NG", http.StatusNotFound)
	if w := call(handler, http.MethodDelete, "/v1/media/"+grant.Asset.ID, rider, "IN", nil, http.StatusConflict); !strings.Contains(w.Body.String(), "MEDIA_RETENTION_REQUIRED") {
		t.Fatal("bound upload fell through to ordinary cleanup")
	}
	complete(handler, grant.Asset.ID, rider, "IN", http.StatusServiceUnavailable)
	assertAsset(call(handler, http.MethodGet, "/v1/media/"+grant.Asset.ID, rider, "IN", nil, http.StatusOK), media.StatePendingScan, 2, "")
	assertAsset(complete(handler, grant.Asset.ID, rider, "IN", http.StatusOK), media.StateReady, 3, "")
	assertAsset(complete(withoutBinding, grant.Asset.ID, rider, "IN", http.StatusOK), media.StateReady, 3, "")
	var versionID, providerSHA string
	if err := root.QueryRow(ctx, `SELECT provider_version_id,provider_checksum_sha256 FROM media.read_delivery_signature_original_storage($1,'IN',$2,$3,$4)`,
		tenant, rider, task, grant.Asset.ID).Scan(&versionID, &providerSHA); err != nil || versionID != fixtureSignatureVersion || providerSHA != request.SHA256 {
		t.Fatal("READY did not persist the authenticated exact version", err)
	}

	rejected := presign(handler, "IN", "bound.example.test")
	assertAsset(complete(handler, rejected.Asset.ID, rider, "IN", http.StatusOK), media.StateRejected, 3, "MALWARE_DETECTED")
	assertAsset(complete(withoutBinding, rejected.Asset.ID, rider, "IN", http.StatusOK), media.StateRejected, 3, "MALWARE_DETECTED")
	mismatch := presign(handler, "IN", "bound.example.test")
	store.mismatch = true
	assertAsset(complete(handler, mismatch.Asset.ID, rider, "IN", http.StatusOK), media.StateRejected, 2, "UPLOAD_METADATA_MISMATCH")
	if store.reads != 3 || scans.Load() != 3 || legacy.scans != 1 || legacy.inspects != 1 || legacy.grants != 2 {
		t.Fatalf("unexpected provider routing or retry count pinned=%d scanner=%d legacy grants=%d inspect=%d scan=%d", store.reads, scans.Load(), legacy.grants, legacy.inspects, legacy.scans)
	}
	t.Run("future server grant fails closed and retries the same original after database time catches up", func(t *testing.T) {
		skewed := newServiceWithClock(func() time.Time { return databaseClock().Add(2 * time.Second) })
		pinned := &signatureOriginalHTTPStorage{t: t, binding: binding, data: data, metadata: legacy.metadata}
		clean := &signatureOriginalClockScanner{}
		if err := skewed.SetSignatureOriginalStorage(pinned, clean); err != nil {
			t.Fatal(err)
		}
		skewedHandler := newHandler(skewed)
		future := presign(skewedHandler, "IN", "bound.example.test")
		complete(skewedHandler, future.Asset.ID, rider, "IN", http.StatusConflict)
		assertAsset(call(skewedHandler, http.MethodGet, "/v1/media/"+future.Asset.ID, rider, "IN", nil, http.StatusOK), media.StatePendingScan, 2, "")
		deadline := time.Now().Add(5 * time.Second)
		for databaseClock().Before(future.Asset.CreatedAt) {
			if time.Now().After(deadline) {
				t.Fatal("database did not reach the bounded future upload grant")
			}
			time.Sleep(20 * time.Millisecond)
		}
		assertAsset(complete(skewedHandler, future.Asset.ID, rider, "IN", http.StatusOK), media.StateReady, 3, "")
		assertAsset(complete(skewedHandler, future.Asset.ID, rider, "IN", http.StatusOK), media.StateReady, 3, "")
		if pinned.reads != 2 || clean.scans != 2 {
			t.Fatal("clock recovery duplicated a completed upload or bypassed scanning", pinned.reads, clean.scans)
		}
		var retainedVersion string
		if err := root.QueryRow(ctx, `SELECT provider_version_id FROM media.read_delivery_signature_original_storage($1,'IN',$2,$3,$4)`, tenant, rider, task, future.Asset.ID).Scan(&retainedVersion); err != nil || retainedVersion != fixtureSignatureVersion {
			t.Fatal("clock recovery changed the pinned original version", retainedVersion, err)
		}
	})
}

type signatureOriginalClockScanner struct{ scans int }

func (s *signatureOriginalClockScanner) ScanSignature(context.Context, []byte) (media.ScanResult, error) {
	s.scans++
	return media.ScanResult{Clean: true}, nil
}

const fixtureSignatureVersion = "fixture-original-version-01"

type signatureOriginalHTTPStorage struct {
	t        *testing.T
	binding  media.SignatureOriginalBinding
	data     []byte
	metadata media.ObjectMetadata
	reads    int
	mismatch bool
}

func (store *signatureOriginalHTTPStorage) Binding() media.SignatureOriginalBinding {
	return store.binding
}

func (store *signatureOriginalHTTPStorage) PresignOriginal(_ context.Context, asset media.Asset, expiry time.Time) (string, map[string]string, error) {
	if asset.TenantID != store.binding.TenantID.String() || asset.Country != store.binding.Country || !asset.UploadExpiresAt.Equal(expiry) {
		store.t.Error("presign route changed the bound scope or deadline")
		return "", nil, media.ErrInvalidRequest
	}
	return "https://bound.example.test/" + asset.ObjectKey, nil, nil
}

func (store *signatureOriginalHTTPStorage) InspectOriginal(context.Context, media.Asset) (media.SignatureOriginalVersion, error) {
	if store.mismatch {
		return media.SignatureOriginalVersion{}, media.ErrInvalidRequest
	}
	return media.SignatureOriginalVersion{VersionID: fixtureSignatureVersion, Metadata: store.metadata}, nil
}

func (store *signatureOriginalHTTPStorage) ReadOriginal(_ context.Context, asset media.Asset, version media.SignatureOriginalVersion) ([]byte, error) {
	if asset.State != media.StatePendingScan || version.VersionID != fixtureSignatureVersion || version.Metadata != store.metadata {
		store.t.Error("completion did not read the inspected version in the pending scan state")
		return nil, media.ErrInvalidRequest
	}
	store.reads++
	return store.data, nil
}

type signatureOriginalLegacyFixture struct {
	t                       *testing.T
	metadata                media.ObjectMetadata
	grants, inspects, scans int
}

func (fixture *signatureOriginalLegacyFixture) PresignPut(_ context.Context, key string, _ media.ObjectMetadata, _ time.Time) (string, map[string]string, error) {
	fixture.grants++
	return "https://legacy.example.test/" + key, nil, nil
}

func (fixture *signatureOriginalLegacyFixture) Present(context.Context, string, string, time.Time) (string, error) {
	fixture.t.Error("signature uploaded through a presentation grant")
	return "", media.ErrDependency
}

func (fixture *signatureOriginalLegacyFixture) Inspect(context.Context, string) (media.ObjectMetadata, error) {
	fixture.inspects++
	return fixture.metadata, nil
}

func (fixture *signatureOriginalLegacyFixture) Scan(context.Context, string) (media.ScanResult, error) {
	fixture.scans++
	return media.ScanResult{Clean: true}, nil
}

func (fixture *signatureOriginalLegacyFixture) Delete(context.Context, string) error {
	fixture.t.Error("a signature reached ordinary storage cleanup")
	return media.ErrDependency
}
