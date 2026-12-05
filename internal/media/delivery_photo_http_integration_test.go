//go:build integration

package media

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type photoLegacyUncalled struct{ t *testing.T }

func (p photoLegacyUncalled) PresignPut(context.Context, string, ObjectMetadata, time.Time) (string, map[string]string, error) {
	p.t.Fatal("bound photo used legacy presigner")
	return "", nil, ErrDependency
}
func (p photoLegacyUncalled) Present(context.Context, string, string, time.Time) (string, error) {
	p.t.Fatal("bound photo used legacy presentation")
	return "", ErrDependency
}
func (p photoLegacyUncalled) Inspect(context.Context, string) (ObjectMetadata, error) {
	p.t.Fatal("bound photo inspected legacy bucket")
	return ObjectMetadata{}, ErrDependency
}
func (p photoLegacyUncalled) Delete(context.Context, string) error {
	p.t.Fatal("bound photo deleted legacy object")
	return ErrDependency
}
func (p photoLegacyUncalled) Scan(context.Context, string) (ScanResult, error) {
	p.t.Fatal("bound photo sent legacy object key to scanner")
	return ScanResult{}, ErrDependency
}

type photoLostFinishRepository struct {
	*PostgresRepository
	lost bool
}

func (r *photoLostFinishRepository) finishDeliveryPhoto(ctx context.Context, a Asset, b deliveryPhotoRecord, j ProcessingJob, v DeliveryPhotoVersion) error {
	err := r.PostgresRepository.finishDeliveryPhoto(ctx, a, b, j, v)
	if err == nil && !r.lost {
		r.lost = true
		return ErrDependency
	}
	return err
}

func TestPostgresDeliveryPhotoBoundHTTPProcessingAndRecovery(t *testing.T) {
	ctx, _, role := photoUploadDatabase(t, "DELIVERY_PHOTO_HTTP_DATABASE_TEST_URL")
	wire := newPhotoUploadWire(t)
	binding := wire.base.binding
	fingerprint, _ := binding.Fingerprint()
	if _, err := role("planext4u_media_owner").Exec(ctx, `INSERT INTO media.delivery_photo_storage_namespaces(id,tenant_id,country,descriptor_sha256)VALUES($1,$2,'IN',$3)`, binding.GenerationID, binding.TenantID, fingerprint); err != nil {
		t.Fatal(err)
	}
	repo, err := NewPostgresRepository(role("planext4u_media_runtime"))
	if err != nil {
		t.Fatal(err)
	}
	storage := wire.storage(t)
	input := append(photoImageFixture(t, 11), []byte("synthetic original location metadata")...)
	processed := append(photoImageFixture(t, 22), []byte("synthetic processed private GPS metadata")...)
	var scans, processes atomic.Int32
	var reject, invalid atomic.Bool
	scanServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
		if err != nil || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/octet-stream" || r.Header.Get("Authorization") != "Bearer synthetic-photo-scanner-token" || len(payload) == 0 {
			t.Error("scanner did not receive protected bytes")
			w.WriteHeader(400)
			return
		}
		scans.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if reject.Load() {
			_, _ = io.WriteString(w, `{"clean":false,"reason_code":"MALWARE_DETECTED"}`)
		} else {
			_, _ = io.WriteString(w, `{"clean":true,"reason_code":""}`)
		}
	}))
	defer scanServer.Close()
	processorServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
		if err != nil || !bytes.Equal(payload, input) || r.Header.Get("Authorization") != "Bearer synthetic-photo-processor-token" || r.Header.Get("X-Planext4u-Photo-Source-Sha256") != photoPayloadSHA(input) {
			t.Error("processor received an unpinned source")
			w.WriteHeader(400)
			return
		}
		processes.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("X-Planext4u-Photo-Source-Sha256", photoPayloadSHA(input))
		w.Header().Set("X-Planext4u-Photo-Processing-Version", PrivateProcessingVersion)
		w.Header().Set("X-Planext4u-Photo-Blur-Checked", "true")
		if invalid.Load() {
			_, _ = io.WriteString(w, "not an image")
		} else {
			_, _ = w.Write(processed)
		}
	}))
	defer processorServer.Close()
	scanURL, _ := url.Parse(scanServer.URL)
	processURL, _ := url.Parse(processorServer.URL)
	scanClient, processClient := scanServer.Client(), processorServer.Client()
	scanClient.Timeout = time.Second
	processClient.Timeout = time.Second
	scanner, err := NewHTTPMalwareScanner(scanURL, scanClient, "synthetic-photo-scanner-token")
	if err != nil {
		t.Fatal(err)
	}
	processor, err := NewHTTPDeliveryPhotoProcessor(processURL, processClient, "synthetic-photo-processor-token")
	if err != nil {
		t.Fatal(err)
	}
	newService := func(configured bool) *Service {
		t.Helper()
		lost := &photoLostFinishRepository{PostgresRepository: repo}
		legacy := photoLegacyUncalled{t: t}
		s, err := NewService(lost, legacy, legacy, legacy, 5*time.Minute, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		if configured {
			if err := s.SetDeliveryPhotoStorage(storage, scanner, processor); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}
	s := newService(true)
	processOne := func(service *Service) (int, error) {
		deadline := time.Now().Add(2 * time.Second)
		for {
			count, err := service.ProcessVisualJobs(ctx, 1)
			if err != nil || count > 0 || time.Now().After(deadline) {
				return count, err
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	handler, err := NewHandler(s)
	if err != nil {
		t.Fatal(err)
	}
	call := func(h http.Handler, method, path, owner, country string, body []byte, want int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Planext4u-Tenant", binding.TenantID.String())
		request.Header.Set("X-Planext4u-Country", country)
		request.Header.Set("X-Planext4u-Subject", owner)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("media %s %s status=%d want=%d body=%s", method, path, response.Code, want, response.Body.String())
		}
		return response
	}
	rider, task := wire.base.asset.OwnerID, wire.base.asset.ResourceID
	payload, _ := json.Marshal(PresignRequest{Purpose: PurposeDeliveryPhoto, ResourceID: task, ContentType: "image/png", SizeBytes: int64(len(input)), SHA256: photoPayloadSHA(input)})
	upload := func() UploadGrant {
		t.Helper()
		response := call(handler, http.MethodPost, "/v1/media/uploads", rider, "IN", payload, 201)
		for _, private := range []string{"object_key", "original_version_id", "derived_version_id", "namespace_id", "descriptor_sha256"} {
			if bytes.Contains(response.Body.Bytes(), []byte(`"`+private+`"`)) {
				t.Fatal("private storage provenance leaked in upload response")
			}
		}
		var grant UploadGrant
		if err := json.Unmarshal(response.Body.Bytes(), &grant); err != nil {
			t.Fatal(err)
		}
		wire.upload(t, grant.UploadURL, grant.Headers, input)
		return grant
	}
	checkStorage := func(wantDerived int) {
		for _, configured := range []bool{true, false} {
			legacyStore := &S3Adapter{client: signaturePurgeOwnerClient{client: storage.upload.client, owner: aws.String(binding.AccountID)}, bucket: "legacy-forbidden", clock: time.Now}
			options := ErasureAssessmentOptions{Scopes: []ErasureAssessmentScope{{TenantID: binding.TenantID.String(), Country: "IN"}}, ObserveVersions: true, ObserveVersionNamespace: true}
			if configured {
				options.DeliveryPhotoStorage = storage
			}
			assessment, err := NewErasureAssessment(repo, legacyStore, options)
			if err != nil {
				t.Fatal(err)
			}
			observed, err := assessment.AssessMedia(ctx, erasureassessment.Scope{TenantID: binding.TenantID.String(), Jurisdiction: "IN", SubjectID: rider})
			if err != nil {
				t.Fatal("bound storage assessment failed", err)
			}
			if configured {
				if observed.Storage.Present != 1 || observed.Storage.MissingCurrent != 0 || observed.VersionStorage.WithData != 1 || observed.VersionNamespace.Complete != 1 || observed.VersionNamespace.OriginalData != 1 || observed.VersionNamespace.RecordedDerivativeData != wantDerived {
					t.Fatalf("two-bucket storage was not observed: %+v %+v %+v", observed.Storage, observed.VersionStorage, observed.VersionNamespace)
				}
			} else if observed.Storage.Unverified != 1 || observed.Storage.MissingCurrent != 0 || observed.VersionStorage.Unverified != 1 || observed.VersionNamespace.Unavailable != 1 {
				t.Fatal("missing namespace configuration was reported as empty legacy storage")
			}
		}
	}
	grant := upload()
	checkStorage(0)
	call(handler, http.MethodPost, "/v1/media/"+grant.Asset.ID+"/complete", rider, "IN", nil, 202)
	call(handler, http.MethodPost, "/v1/media/"+grant.Asset.ID+"/complete", rider, "IN", nil, 202)
	wire.loseProcessedReply = true
	if count, err := processOne(s); err != nil || count != 1 {
		t.Fatal("bound processing or lost SQL reply recovery failed", err, count)
	}
	a, err := repo.Get(ctx, binding.TenantID.String(), rider, grant.Asset.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := repo.readDeliveryPhoto(ctx, a)
	if err != nil || b == nil || !photoReadyMatches(a, *b) || b.original == nil || b.derived == nil || *b.original == *b.derived {
		t.Fatal("READY did not retain exact two-object provenance", err)
	}
	if scans.Load() != 2 || processes.Load() != 1 || len(wire.objects) != 2 || wire.created != 2 {
		t.Fatal("bound processing repeated an effect or lost the original")
	}
	derivedKey := binding.ProcessedBucket + "/" + a.ObjectKey
	if bytes.Contains(wire.objects[derivedKey].payload, []byte("private GPS")) {
		t.Fatal("processed image retained private metadata")
	}
	checkStorage(1)
	if err := s.Delete(ctx, a.TenantID, a.OwnerID, a.ID); err == nil {
		t.Fatal("bound photo admitted legacy deletion")
	}
	restarted := newService(true)
	restartedHandler, err := NewHandler(restarted)
	if err != nil {
		t.Fatal(err)
	}
	call(restartedHandler, http.MethodPost, "/v1/media/"+a.ID+"/complete", rider, "IN", nil, 200)
	if count, err := restarted.ProcessVisualJobs(ctx, 1); err != nil || count != 0 || scans.Load() != 2 || processes.Load() != 1 {
		t.Fatal("restart repeated processing", err, count)
	}
	call(restartedHandler, http.MethodGet, "/v1/media/"+a.ID, rider, "NG", nil, 404)
	call(restartedHandler, http.MethodGet, "/v1/media/"+a.ID, wire.base.pending.Pending.Anchor.PhotoBundle.CustomerID, "IN", nil, 404)
	unconfigured := newService(false)
	missingHandler, err := NewHandler(unconfigured)
	if err != nil {
		t.Fatal(err)
	}
	call(missingHandler, http.MethodPost, "/v1/media/uploads", rider, "IN", payload, 503)
	call(missingHandler, http.MethodPost, "/v1/media/"+a.ID+"/complete", rider, "IN", nil, 200)

	for _, scenario := range []string{"malware", "invalid-processed-image"} {
		t.Run(scenario, func(t *testing.T) {
			reject.Store(scenario == "malware")
			invalid.Store(scenario == "invalid-processed-image")
			grant := upload()
			call(handler, http.MethodPost, "/v1/media/"+grant.Asset.ID+"/complete", rider, "IN", nil, 202)
			if count, err := processOne(s); err != nil || count != 1 {
				t.Fatal("unsafe image did not close durably", err, count)
			}
			got, err := repo.Get(ctx, binding.TenantID.String(), rider, grant.Asset.ID)
			if err != nil || got.State != StateRejected || got.Version != 3 || got.ReadyAt != nil || got.ProcessedAt != nil {
				t.Fatal("unsafe image reached READY", err)
			}
			b, err := repo.readDeliveryPhoto(ctx, got)
			if err != nil || b == nil || b.closed == nil || b.derived != nil {
				t.Fatal("quarantine provenance missing", err)
			}
			if strings.Contains(got.RejectedCode, "synthetic") {
				t.Fatal("private provider detail leaked")
			}
			call(handler, http.MethodPost, "/v1/media/"+got.ID+"/complete", rider, "IN", nil, 200)
		})
	}
}
