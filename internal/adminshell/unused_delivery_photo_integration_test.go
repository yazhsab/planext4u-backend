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
)

func TestPostgresUnusedDeliveryPhotoReceiptHTTPIsScopedAndReadableDuringPause(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "PRIVATE_MEDIA_UNUSED_DELIVERY_PHOTO_HTTP_DATABASE_TEST_URL")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	tenant, rider, task, asset := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	change := "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	integrationfixture.ReadyDeliveryPhoto(t, ctx, root, tenant, "IN", rider, task, asset, now)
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
	mux.HandleFunc("GET /admin/api/v1/policies/data-erasure/unused-photo-tombstones/{change_id}", handler.unusedDeliveryPhotoTombstoneStatus)
	reader := actor(tenant, "IN", true)
	for _, item := range []struct {
		name      string
		principal Principal
		suffix    string
		code      int
	}{
		{"paused current India receipt", reader, change, http.StatusOK},
		{"foreign tenant", actor(uuid.NewString(), "IN", true), change, http.StatusNotFound},
		{"foreign jurisdiction", actor(tenant, "NG", true), change, http.StatusNotFound},
		{"unmanaged token roles", actor(tenant, "IN", false), change, http.StatusForbidden},
		{"caller-supplied country", reader, change + "?country=NG", http.StatusUnprocessableEntity},
		{"invalid receipt ID", reader, "not-a-change", http.StatusUnprocessableEntity},
		{"missing receipt", reader, "change-" + strings.Repeat("a", 64), http.StatusNotFound},
	} {
		t.Run(item.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/admin/api/v1/policies/data-erasure/unused-photo-tombstones/"+item.suffix, nil)
			request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: issue(t, sessions, item.principal)})
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != item.code || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("receipt returned %d, want %d: %s", response.Code, item.code, response.Body)
			}
			if item.code == http.StatusOK && strings.TrimSpace(response.Body.String()) != `{"status":"PROVIDER_PROOF_REQUIRED"}` {
				t.Fatalf("logical receipt reported another outcome or exposed identifiers: %s", response.Body)
			}
			for _, private := range []string{rider, task, asset} {
				if strings.Contains(response.Body.String(), private) {
					t.Fatalf("redacted receipt exposed an owner identifier: %s", private)
				}
			}
		})
	}
}
