package media

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDeliveryPhotoProcessorBindsPinnedSourceAndSanitizes(t *testing.T) {
	input := photoImageFixture(t, 10)
	output := append(photoImageFixture(t, 20), []byte("synthetic private GPS metadata")...)
	for _, name := range []string{"valid", "wrong-source", "missing-blur", "wrong-version", "bad-image", "redirect", "provider-outage"} {
		t.Run(name, func(t *testing.T) {
			var calls int
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
				if err != nil || !bytes.Equal(body, input) || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer synthetic-photo-processor-token" || r.Header.Get("X-Planext4u-Photo-Source-Sha256") != photoPayloadSHA(input) || r.Header.Get("X-Planext4u-Media-Purpose") != string(PurposeDeliveryPhoto) {
					t.Error("processor received unbound bytes")
				}
				if name == "provider-outage" {
					w.WriteHeader(503)
					return
				}
				if name == "redirect" {
					w.Header().Set("Location", "https://forbidden.invalid/private")
					w.WriteHeader(307)
					return
				}
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("X-Planext4u-Photo-Source-Sha256", photoPayloadSHA(input))
				w.Header().Set("X-Planext4u-Photo-Processing-Version", PrivateProcessingVersion)
				w.Header().Set("X-Planext4u-Photo-Blur-Checked", "true")
				if name == "wrong-source" {
					w.Header().Set("X-Planext4u-Photo-Source-Sha256", strings.Repeat("f", 64))
				}
				if name == "missing-blur" {
					w.Header().Del("X-Planext4u-Photo-Blur-Checked")
				}
				if name == "wrong-version" {
					w.Header().Set("X-Planext4u-Photo-Processing-Version", "unknown")
				}
				if name == "bad-image" {
					_, _ = w.Write([]byte("not an image"))
					return
				}
				_, _ = w.Write(output)
			}))
			defer server.Close()
			u, _ := url.Parse(server.URL)
			client := server.Client()
			client.Timeout = time.Second
			processor, err := NewHTTPDeliveryPhotoProcessor(u, client, "synthetic-photo-processor-token")
			if err != nil {
				t.Fatal(err)
			}
			processed, err := processor.ProcessDeliveryPhoto(t.Context(), input, "image/png")
			if name != "valid" {
				if err == nil || len(processed.Payload) != 0 || calls != 1 {
					t.Fatal("unattested result or redirect accepted", err, calls)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			canonical, err := sanitizeDeliveryPhoto(t.Context(), processed.Payload, processed.ContentType)
			if err != nil || bytes.Contains(canonical.Payload, []byte("private GPS")) || !validDeliveryPhotoBytes(canonical.Payload, "image/png") {
				t.Fatal("private image metadata survived sanitization", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := sanitizeDeliveryPhoto(ctx, processed.Payload, processed.ContentType); err == nil {
				t.Fatal("cancelled processing succeeded")
			}
		})
	}
	if validDeliveryPhotoBytes(input, "image/jpeg") || validDeliveryPhotoBytes([]byte("invalid"), "image/png") {
		t.Fatal("MIME or image decoding mismatch accepted")
	}
	u, _ := url.Parse("http://unprotected.invalid/processor")
	if _, err := NewHTTPDeliveryPhotoProcessor(u, &http.Client{Timeout: time.Second}, "synthetic-photo-processor-token"); err == nil {
		t.Fatal("non-TLS byte processor accepted")
	}
}
