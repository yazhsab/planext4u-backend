package localverticals

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHomeHTTPEmptyCollectionsCreateReplayAndOwnedPage(t *testing.T) {
	service := localTestService(t, func() time.Time { return time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC) })
	handler, err := NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"title":"Synthetic empty-collection draft","property_type":"APARTMENT","purpose":"SALE","locality":"Chennai Demo","latitude":13.0827,"longitude":80.2707,"area_sq_ft":1200,"bedrooms":2,"price":{"amount_minor":500000000,"currency":"INR"},"amenities":[],"media_asset_ids":[]}`)
	call := func(method, path string, payload []byte) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Planext4u-Tenant", "tenant-synthetic-001")
		request.Header.Set("X-Planext4u-Country", "IN")
		request.Header.Set("X-Planext4u-Subject", "customer-unverified-empty")
		request.Header.Set("X-Planext4u-Roles", "CUSTOMER")
		request.Header.Set("Idempotency-Key", "home-empty-http-regression-001")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	read := func(response *httptest.ResponseRecorder, wantStatus int) map[string]any {
		t.Helper()
		if response.Code != wantStatus {
			t.Fatalf("status%d: %s", response.Code, response.Body.String())
		}
		var value map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	assertArrays := func(value map[string]any, keys ...string) {
		t.Helper()
		for _, key := range keys {
			array, ok := value[key].([]any)
			if !ok || len(array) != 0 {
				t.Fatalf("%s must be a non-null empty array: %#v", key, value[key])
			}
		}
	}
	created := read(call(http.MethodPost, "/v1/homes/listings", body), http.StatusCreated)
	assertArrays(created, "amenities", "media_asset_ids")
	if created["status"] != "DRAFT" || created["kyc_verified"] != false {
		t.Fatal("response fabricated publication or KYC", created)
	}
	id := created["id"].(string)
	replayedResponse := call(http.MethodPost, "/v1/homes/listings", body)
	replayed := read(replayedResponse, http.StatusCreated)
	assertArrays(replayed, "amenities", "media_asset_ids")
	if replayed["id"] != id || replayedResponse.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("response repair created a second draft or lost replay")
	}
	owned := read(call(http.MethodGet, "/v1/homes/owned", nil), http.StatusOK)
	items, ok := owned["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatal("expected one owned draft", owned)
	}
	assertArrays(items[0].(map[string]any), "amenities", "media_asset_ids")
	detail := read(call(http.MethodGet, "/v1/homes/listings/"+id, nil), http.StatusOK)
	assertArrays(detail, "amenities", "media")
}

func TestHomeHTTPResponseRepairsLegacyWireWithoutChangingStoredSnapshot(t *testing.T) {
	value := HomeListing{ID: "existing-draft", Title: "Synthetic existing draft", Status: "DRAFT", Amenities: nil, MediaAssetIDs: nil, AllowedActions: nil}
	before, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	for _, response := range []any{value, &value, HomePage{Items: []HomeListing{value}}, PublicHomeListing{ID: value.ID}, PublicHomePage{Items: []PublicHomeListing{{ID: value.ID}}}} {
		writer := httptest.NewRecorder()
		writeJSON(writer, http.StatusOK, response)
		var decoded map[string]any
		if err = json.Unmarshal(writer.Body.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		if items, ok := decoded["items"].([]any); ok {
			decoded = items[0].(map[string]any)
		}
		for _, key := range []string{"amenities", "allowed_actions"} {
			if _, ok := decoded[key].([]any); !ok {
				t.Fatalf("legacy HTTP %s remains null", key)
			}
		}
	}
	after, err := json.Marshal(value)
	if err != nil || !bytes.Equal(before, after) || value.Amenities != nil || value.MediaAssetIDs != nil || value.AllowedActions != nil {
		t.Fatal("HTTP normalization changed stored representation", err)
	}
}
