package media

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMediaHandlerDeniesMissingAndCrossOwnerScope(t *testing.T) {
	t.Parallel()
	service, _, _, _ := mediaFixture(t)
	handler, _ := NewHandler(service)

	request := httptest.NewRequest(http.MethodPost, "/v1/media/uploads", bytes.NewBufferString(`{"purpose":"CATALOG_IMAGE","content_type":"image/jpeg","size_bytes":4096,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("missing scope status = %d", response.Code)
	}

	grant, _ := service.Presign(request.Context(), "tenant-synthetic", "IN", "owner-a", validRequest())
	request = httptest.NewRequest(http.MethodGet, "/v1/media/"+grant.Asset.ID, nil)
	request.Header.Set("X-Planext4u-Tenant", "tenant-synthetic")
	request.Header.Set("X-Planext4u-Country", "IN")
	request.Header.Set("X-Planext4u-Subject", "owner-b")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("cross-owner status = %d body=%s", response.Code, response.Body.String())
	}
}

func TestOwnerDeletePreservesReadyDeliverySignature(t *testing.T) {
	t.Parallel()
	testOwnerDeletePreservesRetainedUpload(t, signatureTestRequest())
}

func TestOwnerDeletePreservesReadyIdentityDocument(t *testing.T) {
	t.Parallel()
	testOwnerDeletePreservesRetainedUpload(t, PresignRequest{
		Purpose: PurposeIdentityDocument, ContentType: "image/png", SizeBytes: 4096, SHA256: strings.Repeat("a", 64),
	})
}

func testOwnerDeletePreservesRetainedUpload(t *testing.T, input PresignRequest) {
	t.Helper()
	ctx := t.Context()
	service, objects, _, _ := mediaFixture(t)
	handler, err := NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	presign := func() Asset {
		t.Helper()
		grant, err := service.Presign(ctx, "tenant-synthetic", "IN", "rider-synthetic", input)
		if err != nil {
			t.Fatal(err)
		}
		return grant.Asset
	}
	deleteAsOwner := func(asset Asset) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodDelete, "/v1/media/"+asset.ID, nil)
		request.Header.Set("X-Planext4u-Tenant", asset.TenantID)
		request.Header.Set("X-Planext4u-Country", asset.Country)
		request.Header.Set("X-Planext4u-Subject", asset.OwnerID)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	uploaded := presign()
	objects.metadata[uploaded.ObjectKey] = ObjectMetadata{ContentType: uploaded.ContentType, SizeBytes: uploaded.SizeBytes, SHA256: uploaded.SHA256}
	ready, err := service.Complete(ctx, uploaded.TenantID, uploaded.OwnerID, uploaded.ID)
	if err != nil || ready.State != StateReady {
		t.Fatalf("complete upload state=%s err=%v", ready.State, err)
	}
	blocked := deleteAsOwner(ready)
	if blocked.Code != http.StatusConflict || !strings.Contains(blocked.Body.String(), `"code":"MEDIA_RETENTION_REQUIRED"`) || !strings.Contains(blocked.Body.String(), `"retryable":false`) {
		t.Fatalf("delete retained upload response=%d %s", blocked.Code, blocked.Body.String())
	}
	stored, err := service.Get(ctx, ready.TenantID, ready.OwnerID, ready.ID)
	if err != nil || stored.State != StateReady || stored.Version != ready.Version || objects.deleted[ready.ObjectKey] {
		t.Fatalf("retained upload changed state=%s version=%d err=%v", stored.State, stored.Version, err)
	}
	if _, found, err := service.repository.(ProcessingQueue).ClaimProcessing(ctx); err != nil || found {
		t.Fatalf("retained upload queued for cleanup found=%v err=%v", found, err)
	}

	pending := presign()
	if response := deleteAsOwner(pending); response.Code != http.StatusNoContent || !objects.deleted[pending.ObjectKey] {
		t.Fatalf("discard unused upload response=%d %s", response.Code, response.Body.String())
	}
}

func TestMediaHandlerResolvesTypedPublicPresentation(t *testing.T) {
	t.Parallel()
	service, objects, _, _ := mediaFixture(t)
	grant, _ := service.Presign(context.Background(), "tenant-synthetic", "IN", "vendor-a", validRequest())
	objects.metadata[grant.Asset.ObjectKey] = ObjectMetadata{ContentType: grant.Asset.ContentType, SizeBytes: grant.Asset.SizeBytes, SHA256: grant.Asset.SHA256}
	if _, err := service.Complete(context.Background(), "tenant-synthetic", "vendor-a", grant.Asset.ID); err != nil {
		t.Fatal(err)
	}
	handler, _ := NewHandler(service)
	request := httptest.NewRequest(http.MethodPost, "/v1/media/presentations:resolve", bytes.NewBufferString(`{"asset_ids":["`+grant.Asset.ID+`"]}`))
	request.Header.Set("X-Planext4u-Tenant", "tenant-synthetic")
	request.Header.Set("X-Planext4u-Country", "IN")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	body := response.Body.String()
	if response.Code != http.StatusOK || !strings.Contains(body, `"asset_id":"`+grant.Asset.ID+`"`) ||
		!strings.Contains(body, `"alt_text":"Fresh milk bottle"`) || !strings.Contains(body, `"width":1200`) ||
		!strings.Contains(body, `"expires_at":`) || strings.Contains(body, `"owner_id"`) {
		t.Fatalf("response=%d %s", response.Code, body)
	}
}
