//go:build integration

package adminshell

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func TestPostgresBoundDeliveryPhotoJobHTTPIsScopedAndReadableDuringPause(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "BOUND_PHOTO_ADMIN_HTTP_DATABASE_TEST_URL")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	tenant, rider, task, asset := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	change := "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	// Build sealed upload provenance through the restricted owner API. The
	// historical request below tests disclosure only; actual independent
	// physical approval and worker execution are covered by Fulfillment's gate.
	namespace, journal := uuid.New(), uuid.New()
	descriptor := strings.Repeat("d", 64)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media.delivery_photo_storage_namespaces(id,tenant_id,country,descriptor_sha256,provisioned_at)VALUES($1,$2,'IN',$3,$4)`, namespace, tenant, descriptor, now.Add(-10*time.Minute))
	exec(`INSERT INTO media.bound_delivery_photo_erasure_namespaces(namespace_id,journal_namespace_id,journal_descriptor_sha256)VALUES($1,$2,$3)`, namespace, journal, descriptor)
	app := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_runtime")
	args := []any{tenant, "IN", rider, task, asset, namespace, descriptor}
	var ok bool
	if err := app.QueryRow(ctx, `SELECT media.create_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,'image/png',repeat('a',64),9,$8,$9)`, append(args, now.Add(-time.Minute), now.Add(5*time.Minute))...).Scan(&ok); err != nil || !ok {
		t.Fatal("upload grant", err)
	}
	if err := app.QueryRow(ctx, `SELECT media.queue_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,'original-version')`, args...).Scan(&ok); err != nil || !ok {
		t.Fatal("queue", err)
	}
	repo, err := media.NewPostgresRepository(app)
	if err != nil {
		t.Fatal(err)
	}
	var job media.ProcessingJob
	for limit := time.Now().Add(time.Second); ; {
		var found bool
		job, found, err = repo.ClaimProcessing(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if found {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("processing job unavailable")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := app.QueryRow(ctx, `SELECT media.finish_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,$8,'original-version','derived-version',repeat('b',64),'image/png',9)`, append(args, job.Token)...).Scan(&ok); err != nil || !ok {
		t.Fatal("sealed bundle", err)
	}
	// A historical immutable receipt fixture tests disclosure only. Actual
	// restricted creation and independent approval are covered by the owner gate.
	if _, err := root.Exec(ctx, `INSERT INTO media.unused_delivery_photo_tombstones
		(asset_id,change_id,tenant_id,country,rider_id,task_id,order_id,customer_id,used_photo_id,retained_revision,
		policy_revision,evidence_id,catalog_fingerprint,last_retained_at,cutoff_at,reserved_at)
		VALUES($1,$2,$3,'IN',$4,$5,$6,$7,$8,3,1,$9,$10,$11,$11,$11)`,
		asset, change, tenant, rider, task, uuid.NewString(), uuid.NewString(), uuid.NewString(),
		uuid.NewString(), erasurepolicy.CatalogFingerprint(), now); err != nil {
		t.Fatal(err)
	}
	physical := "change-" + strings.Repeat("e", 64)
	exec(`INSERT INTO media.bound_delivery_photo_erasure_requests(change_id,asset_id,reservation_change_id,tenant_id,country,rider_id,task_id,order_id,customer_id,used_photo_id,namespace_id,descriptor_sha256,journal_namespace_id,journal_descriptor_sha256,queued_at)
        SELECT $1,asset_id,change_id,tenant_id,country,rider_id,task_id,order_id,customer_id,used_photo_id,$2,$3,$4,$3,clock_timestamp() FROM media.unused_delivery_photo_tombstones WHERE asset_id=$5`, physical, namespace, descriptor, journal, asset)
	exec(`INSERT INTO media.bound_delivery_photo_erasure_approvals(change_id,request_id,policy_revision,evidence_id,catalog_fingerprint)VALUES($1,$1,1,$2,$3)`, physical, uuid.New(), erasurepolicy.CatalogFingerprint())
	exec(`INSERT INTO media.bound_delivery_photo_erasure_jobs(asset_id,request_id,original_version_id,original_sha256,derived_version_id,derived_sha256,content_type,size_bytes,grant_created_at,grant_expires_at,sealed_at,tombstoned_at,last_retained_at,reservation_record,reservation_sha256,next_attempt_at)
        SELECT asset_id,$1,original_version_id,grant_checksum_sha256,derived_version_id,derived_checksum_sha256,derived_content_type,derived_size_bytes,grant_created_at,grant_expires_at,sealed_at,sealed_at,grant_expires_at,'synthetic-disclosure-only',encode(sha256(convert_to('synthetic-disclosure-only','UTF8')),'hex'),clock_timestamp() FROM media.delivery_photo_uploads WHERE asset_id=$2`, physical, asset)
	change = physical
	actor := func(tenant, country string, managed bool) Principal {
		p := Principal{SessionID: uuid.NewString(), DisplayName: "Synthetic India privacy reviewer", TenantID: tenant, SubjectID: uuid.NewString(), SelectedCountry: country,
			AllowedCountries: []string{country}, Roles: []Role{RoleSuperAdmin}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
		if managed {
			if _, err := root.Exec(ctx, `INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
				VALUES($1,$2,$3,$4,1,$5)`, tenant, country, p.SubjectID, []string{adminpolicy.SuperAdmin}, now); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	policy, err := adminpolicy.NewService(admin, clock)
	if err != nil {
		t.Fatal(err)
	}
	policy.SetErasureRegistryEnabled(true)
	registry, err := erasurepolicy.NewService(admin)
	if err != nil {
		t.Fatal(err)
	}
	// Both the private-media parent and photo execution flags remain off.
	sessions, _ := NewMemorySessionStore(clock)
	handler := &Handler{sessions: sessions, clock: clock, policy: policy, erasureRead: policy, erasureRegistry: registry, requireMFA: true}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/v1/policies/data-erasure/bound-photo-jobs/{change_id}", handler.boundDeliveryPhotoErasureStatus)
	reader := actor(tenant, "IN", true)
	readOnly := actor(tenant, "IN", true)
	exec(`UPDATE configuration.admin_role_bindings SET roles=ARRAY['PROGRAM_ADMIN'] WHERE subject_id=$1`, readOnly.SubjectID)
	exec(`INSERT INTO configuration.admin_policy_revisions VALUES($1,'IN',1)`, tenant)
	exec(`INSERT INTO configuration.admin_permission_cells VALUES($1,'IN','PROGRAM_ADMIN','PROGRAM_SETUP','PUBLISH',false,1,'synthetic-read-only')`, tenant)
	for _, item := range []struct {
		name      string
		principal Principal
		suffix    string
		code      int
	}{
		{"paused current India receipt", reader, change, http.StatusOK},
		{"current read permission without publication", readOnly, change, http.StatusOK},
		{"foreign tenant", actor(uuid.NewString(), "IN", true), change, http.StatusNotFound},
		{"foreign jurisdiction", actor(tenant, "NG", true), change, http.StatusNotFound},
		{"unmanaged token roles", actor(tenant, "IN", false), change, http.StatusForbidden},
		{"caller-supplied country", reader, change + "?country=NG", http.StatusUnprocessableEntity},
		{"invalid receipt ID", reader, "not-a-change", http.StatusUnprocessableEntity},
		{"missing receipt", reader, "change-" + strings.Repeat("a", 64), http.StatusNotFound},
	} {
		t.Run(item.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/admin/api/v1/policies/data-erasure/bound-photo-jobs/"+item.suffix, nil)
			request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: issue(t, sessions, item.principal)})
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != item.code || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("receipt returned %d, want %d: %s", response.Code, item.code, response.Body)
			}
			if item.code == http.StatusOK && strings.TrimSpace(response.Body.String()) != `{"status":"QUEUED"}` {
				t.Fatalf("physical job reported another outcome or exposed identifiers: %s", response.Body)
			}
			for _, private := range []string{rider, task, asset, namespace.String(), journal.String(), descriptor, "original-version", "derived-version"} {
				if strings.Contains(response.Body.String(), private) {
					t.Fatalf("redacted receipt exposed an owner identifier: %s", private)
				}
			}
		})
	}
	exec(`UPDATE configuration.admin_role_bindings SET roles='{}' WHERE subject_id=$1`, reader.SubjectID)
	request := httptest.NewRequest(http.MethodGet, "/admin/api/v1/policies/data-erasure/bound-photo-jobs/"+change, nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: issue(t, sessions, reader)})
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("revoked reader retained job access", response.Code)
	}
}
