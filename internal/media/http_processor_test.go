package media

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestPrivateProcessorRequiresAnAuthenticatedMatchingAttestation(t *testing.T) {
	for _, response := range []struct {
		body     string
		accepted bool
	}{
		{`{"processed":true,"purpose":"DELIVERY_PHOTO"}`, true},
		{`{"processed":false,"purpose":"DELIVERY_PHOTO"}`, false},
		{`{"processed":true,"purpose":"SOCIAL_VIDEO"}`, false},
		{`{"processed":true,"purpose":"DELIVERY_PHOTO"} {}`, false},
		{`{"processed":true,"purpose":"DELIVERY_PHOTO","untrusted":true}`, false},
	} {
		t.Run(response.body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Authorization") != "Bearer private-processor-test-token" {
					t.Error("missing processor authentication")
				}
				var input map[string]string
				if json.NewDecoder(request.Body).Decode(&input) != nil || input["purpose"] != "DELIVERY_PHOTO" || input["object_key"] != "tenants/test/owners/owner/media/asset" {
					t.Error("invalid processor request")
				}
				_, _ = writer.Write([]byte(response.body))
			}))
			defer server.Close()
			endpoint, _ := url.Parse(server.URL)
			processor, err := NewHTTPPrivateProcessor(endpoint, &http.Client{Timeout: time.Second}, "private-processor-test-token")
			if err != nil {
				t.Fatal(err)
			}
			err = processor.Process(context.Background(), "tenants/test/owners/owner/media/asset", PurposeDeliveryPhoto)
			if (err == nil) != response.accepted {
				t.Fatalf("accepted=%v err=%v", response.accepted, err)
			}
		})
	}
}
