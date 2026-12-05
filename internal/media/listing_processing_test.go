package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestListingImagesRequireSanitizationAndLegacyReadyCanBeReprocessed(t *testing.T) {
	for _, purpose := range []Purpose{PurposeHomeListing, PurposeClassifiedImage} {
		t.Run(string(purpose), func(t *testing.T) {
			service, objects, now := newProcessingFixture(t)
			service.signer = privateReadTestSigner{}
			var imageBytes bytes.Buffer
			pixels := image.NewRGBA(image.Rect(0, 0, 2, 3))
			pixels.Set(0, 0, color.RGBA{R: 20, G: 30, B: 40, A: 255})
			if err := png.Encode(&imageBytes, pixels); err != nil {
				t.Fatal(err)
			}
			request := fixturePrivateRequest(purpose, "", "image/png", imageBytes.Bytes())
			grant, err := service.Presign(t.Context(), "tenant-synthetic", "IN", "seller-a", request)
			if err != nil {
				t.Fatal(err)
			}
			objects.putFixture(grant.Asset.ObjectKey, request.ContentType, imageBytes.Bytes())
			// A historical READY object has no proof of decoding/re-encoding and EXIF stripping.
			legacy := grant.Asset
			legacy.State, legacy.ReadyAt, legacy.Version = StateReady, now, 2
			if err := service.repository.Update(t.Context(), legacy, 1); err != nil {
				t.Fatal(err)
			}
			*now = now.Add(24 * time.Hour)
			signer, err := NewPrivateReadSigner([]byte(strings.Repeat("k", 32)), func() time.Time { return *now })
			if err != nil {
				t.Fatal(err)
			}
			service.SetPrivateReadVerifier(signer)
			claims := PrivateReadClaims{TenantID: "tenant-synthetic", Country: "IN", RequesterID: "buyer-b", OwnerID: "seller-a", AssetID: legacy.ID, Purpose: purpose, ListingID: "listing-001", ExpiresAt: now.Add(time.Minute).Unix()}
			token, err := signer.Issue(claims)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, token); !errors.Is(err, ErrNotFound) {
				t.Fatalf("raw legacy image readable: %v", err)
			}
			if queued, err := service.Complete(t.Context(), claims.TenantID, claims.OwnerID, legacy.ID); err != nil || queued.State != StatePendingScan {
				t.Fatalf("legacy image did not queue %+v %v", queued, err)
			}
			if _, err := service.ProcessVisualJobs(t.Context(), 1); !errors.Is(err, ErrDependency) {
				t.Fatalf("missing decoder made image ready: %v", err)
			}
			if _, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, token); !errors.Is(err, ErrNotFound) {
				t.Fatalf("pending raw image became readable: %v", err)
			}
			calls := 0
			local, err := NewVisualProcessor(objects, "", "")
			if err != nil {
				t.Fatal(err)
			}
			service.visualProcessor = visualProcessFunc(func(ctx context.Context, key string, actual Purpose) (ProcessedVisual, error) {
				calls++
				if actual != purpose {
					t.Fatalf("wrong purpose %s", actual)
				}
				return local.ProcessVisual(ctx, key, actual)
			})
			processingRetryDue(t, service, legacy.ID)
			ready := processFixtureReady(t, service, claims.TenantID, claims.OwnerID, legacy.ID)
			if !sealedVisualAsset(ready) || ready.Width != 2 || ready.Height != 3 || ready.ObjectKey == legacy.ObjectKey {
				t.Fatalf("actual decoded image unavailable %+v", ready)
			}

			if _, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, token); err != nil {
				t.Fatalf("sanitized image unavailable: %v", err)
			}
			if _, err := service.Complete(t.Context(), claims.TenantID, claims.OwnerID, legacy.ID); err != nil || calls != 1 {
				t.Fatalf("completion replay processed again: %d %v", calls, err)
			}
			// Remote domain validation must require the persisted processing marker too.
			raw := legacy
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(raw) }))
			defer server.Close()
			base, _ := url.Parse(server.URL)
			validator, _ := NewHTTPReferenceValidator(base, &http.Client{Timeout: time.Second})
			if err := validator.Validate(t.Context(), claims.TenantID, claims.Country, claims.OwnerID, legacy.ID, purpose); !errors.Is(err, ErrConflict) {
				t.Fatalf("unprocessed reference accepted: %v", err)
			}
			raw = ready
			if err := validator.Validate(t.Context(), claims.TenantID, claims.Country, claims.OwnerID, legacy.ID, purpose); err != nil {
				t.Fatalf("sanitized reference denied: %v", err)
			}
		})
	}
}
func TestListingProcessorRequiresExplicitDecodeAndMetadataAttestation(t *testing.T) {
	for _, result := range []struct {
		body    string
		allowed bool
	}{
		{`{"processed":true,"purpose":"HOME_LISTING"}`, false},
		{`{"processed":true,"purpose":"HOME_LISTING","metadata_stripped":true}`, false},
		{`{"processed":true,"purpose":"HOME_LISTING","metadata_stripped":true,"decoded_image":true}`, true},
		{`{"processed":true,"purpose":"CLASSIFIED_IMAGE","metadata_stripped":true,"decoded_image":true}`, false},
	} {
		t.Run(result.body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var input map[string]any
				if json.NewDecoder(r.Body).Decode(&input) != nil || input["strip_metadata"] != true || input["reencode_image"] != true {
					t.Error("processor did not require decoded sanitized image")
				}
				_, _ = w.Write([]byte(result.body))
			}))
			defer server.Close()
			endpoint, _ := url.Parse(server.URL)
			processor, err := NewHTTPPrivateProcessor(endpoint, &http.Client{Timeout: time.Second}, "synthetic-processor-token")
			if err != nil {
				t.Fatal(err)
			}
			err = processor.Process(t.Context(), "tenants/test/owners/seller/media/asset", PurposeHomeListing)
			if (err == nil) != result.allowed {
				t.Fatalf("allowed=%v err=%v", result.allowed, err)
			}
		})
	}
}

type visualProcessFunc func(context.Context, string, Purpose) (ProcessedVisual, error)

func (f visualProcessFunc) ProcessVisual(ctx context.Context, key string, purpose Purpose) (ProcessedVisual, error) {
	return f(ctx, key, purpose)
}
