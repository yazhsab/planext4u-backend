//go:build integration

package media_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func TestPostgresMediaSignatureRoutesRequireExactRestoreAdmission(t *testing.T) {
	const env = "MEDIA_SIGNATURE_RESTORE_ADMISSION_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || target.Hostname() != "127.0.0.1" || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("Media restore admission requires a disposable local database")
		}
	}
	f := newExpiredErasureFixture(t, env)
	app := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_runtime")
	owner := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_owner")
	signature := f.closedDeliverySignature(f.subject, "IN", false)
	otherCountry := f.closedDeliverySignature(f.subject, "NG", false)
	legacy := &signatureOriginalLegacyFixture{t: t}
	newHandler := func(checkpoints ...media.SignatureRestoreCheckpoint) http.Handler {
		t.Helper()
		repository, err := media.NewPostgresRepository(app)
		if err != nil || repository.SignatureRestoreAuthorityReady(f.ctx) != nil {
			t.Fatal("signature restore owner authority unavailable", err)
		}
		repository.SetSignatureRestoreCheckpoints(checkpoints)
		service, err := media.NewService(repository, legacy, legacy, legacy, 5*time.Minute, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		handler, err := media.NewHandler(service)
		if err != nil {
			t.Fatal(err)
		}
		return handler
	}
	call := func(handler http.Handler, method, path, country string, body []byte, want int) {
		t.Helper()
		r := httptest.NewRequestWithContext(f.ctx, method, path, bytes.NewReader(body))
		r.Header.Set("X-Planext4u-Tenant", f.tenant)
		r.Header.Set("X-Planext4u-Country", country)
		r.Header.Set("X-Planext4u-Subject", f.subject)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("Media %s returned %d, want %d: %s", method, w.Code, want, w.Body.String())
		}
	}
	path := "/v1/media/" + signature.ID
	unconfigured := newHandler()
	call(unconfigured, http.MethodGet, path, "IN", nil, http.StatusOK)
	digest := func(ch string) string { return strings.Repeat(ch, 64) }
	checkpoint := media.SignatureRestoreCheckpoint{
		SignatureRestoreScope: media.SignatureRestoreScope{TenantID: uuid.MustParse(f.tenant), Country: "IN", NamespaceID: uuid.New()},
		JournalID:             uuid.New(), RestoreID: uuid.New(), DescriptorSHA256: digest("a"), JournalDescriptorSHA256: digest("b"),
		Ref: mediaerasurejournal.CheckpointRef{Generation: 1, SHA256: digest("c")}, InventorySHA256: digest("d"),
	}
	f.exec(`INSERT INTO media.delivery_signature_storage_namespaces(id,tenant_id,country,descriptor_sha256) VALUES($1,$2,'IN',$3)`, checkpoint.NamespaceID, f.tenant, checkpoint.DescriptorSHA256)
	f.exec(`INSERT INTO media.bound_delivery_signature_erasure_namespaces(namespace_id,journal_namespace_id,journal_descriptor_sha256) VALUES($1,$2,$3)`,
		checkpoint.NamespaceID, checkpoint.JournalID, checkpoint.JournalDescriptorSHA256)
	begin := func() {
		t.Helper()
		var state string
		if err := owner.QueryRow(f.ctx, `SELECT media.begin_bound_delivery_signature_restore($1,'IN',$2,$3,$4,$5,1,$6,$7,'[]'::jsonb,$8)`,
			f.tenant, checkpoint.NamespaceID, checkpoint.DescriptorSHA256, checkpoint.JournalID, checkpoint.JournalDescriptorSHA256,
			checkpoint.Ref.SHA256, checkpoint.InventorySHA256, checkpoint.RestoreID).Scan(&state); err != nil || state != "QUARANTINED" {
			t.Fatal("begin exact incident", state, err)
		}
	}
	finish := func() {
		t.Helper()
		var state string
		if err := owner.QueryRow(f.ctx, `SELECT media.finish_bound_delivery_signature_restore($1,'IN',$2,$3,$4)`,
			f.tenant, checkpoint.NamespaceID, checkpoint.Ref.SHA256, checkpoint.RestoreID).Scan(&state); err != nil || state != "RELEASED" {
			t.Fatal("release exact empty checkpoint", state, err)
		}
	}
	begin()
	call(unconfigured, http.MethodGet, path, "IN", nil, http.StatusServiceUnavailable)
	call(unconfigured, http.MethodGet, path, "NG", nil, http.StatusNotFound)
	call(unconfigured, http.MethodPost, path+"/complete", "IN", nil, http.StatusServiceUnavailable)
	call(unconfigured, http.MethodDelete, path, "IN", nil, http.StatusServiceUnavailable)
	request, err := json.Marshal(media.PresignRequest{Purpose: media.PurposeDeliverySignature, ResourceID: signature.ResourceID,
		ContentType: "image/png", SizeBytes: 16, SHA256: digest("e")})
	if err != nil {
		t.Fatal(err)
	}
	call(unconfigured, http.MethodPost, "/v1/media/uploads", "IN", request, http.StatusServiceUnavailable)
	call(unconfigured, http.MethodGet, "/v1/media/"+otherCountry.ID, "NG", nil, http.StatusOK)
	if legacy.grants != 0 || legacy.inspects != 0 {
		t.Fatal("quarantined request reached the object provider")
	}
	finish()
	call(unconfigured, http.MethodGet, path, "IN", nil, http.StatusServiceUnavailable)
	admitted := newHandler(checkpoint)
	call(admitted, http.MethodGet, path, "IN", nil, http.StatusOK)
	checkpoint.RestoreID = uuid.New()
	begin()
	call(admitted, http.MethodGet, path, "IN", nil, http.StatusServiceUnavailable)
	finish()
	call(admitted, http.MethodGet, path, "IN", nil, http.StatusServiceUnavailable)
	call(newHandler(checkpoint), http.MethodGet, path, "IN", nil, http.StatusOK)
}
