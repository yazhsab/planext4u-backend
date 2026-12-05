//go:build integration

package catalog_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/catalog"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/organization"
)

func TestPostgresCatalogGeographicDiscoverySignedGateway(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "CATALOG_GEOGRAPHY_DATABASE_TEST_URL")
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	tenant, customer, vendor, nationalVendor := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	integrationfixture.SupplierAuthority(t, ctx, root, clock, tenant, customer, vendor, "BOOKING")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(id, kind string, priority int, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO catalog.items(id,tenant_id,country,kind,title,status,priority,version,published_at,updated_at)
		 VALUES($1,$2,'IN',$3,$4,'PUBLISHED',$5,1,$6,$6)`, id, tenant, kind, raw, priority, now)
	}
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, nationalVendor, tenant, now)
	exec(`INSERT INTO identity.identity_roles VALUES($1,'VENDOR',$2)`, nationalVendor, now)
	exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Synthetic national vendor','PRODUCT','Fixture',true,$4,$4)`, uuid.NewString(), tenant, nationalVendor, now)
	for _, subject := range []string{vendor, nationalVendor} {
		exec(`INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,revision,enrolled_at,status_changed_at,updated_at) VALUES($1,'IN',$2,ARRAY['RETAILER_OWNER'],'RETAILER_OWNER','ONLINE',1,$3,$3,$3)`, tenant, subject, now)
	}
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	geo, _ := commercialgeo.NewService(admin, clock)
	auth := commercialgeo.Authorization{TenantID: tenant, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent synthetic catalog geographic review"}
	apply := func(action, target string, input any) {
		t.Helper()
		auth.ChangeID = uuid.NewString()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		if err := geo.Apply(ctx, auth, action, target, raw); err != nil {
			t.Fatal(action, err)
		}
	}
	var nation, originState, originCity string
	if err := root.QueryRow(ctx, `SELECT c.id::text,s.id::text,n.id::text FROM configuration.geography_nodes c
		JOIN configuration.geography_nodes s ON s.id=c.parent_id JOIN configuration.geography_nodes n ON n.id=s.parent_id
		WHERE c.tenant_id=$1 AND c.kind='CITY'`, tenant).Scan(&originCity, &originState, &nation); err != nil {
		t.Fatal(err)
	}
	org, _ := organization.NewService(admin, clock)
	createGeo := func(input organization.GeographyInput) {
		t.Helper()
		raw, _ := json.Marshal(input)
		err := org.Apply(ctx, organization.Authorization{TenantID: tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: auth.RequestedBy, ApprovedBy: auth.ApprovedBy, Reason: auth.Reason, GlobalAuthority: true}, organization.CreateGeography, input.ID, raw)
		if err != nil {
			t.Fatal(err)
		}
	}
	secondState, thirdState, secondCity, thirdCity := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	createGeo(organization.GeographyInput{ID: secondState, ParentID: nation, Kind: "STATE", Code: "SECOND", Name: "Second state", ZoneCode: "SOUTH"})
	createGeo(organization.GeographyInput{ID: thirdState, ParentID: nation, Kind: "STATE", Code: "THIRD", Name: "Third state", ZoneCode: "NORTH"})
	createGeo(organization.GeographyInput{ID: secondCity, ParentID: secondState, Kind: "CITY", Code: "SECOND", Name: "Second city", PostalCodes: []string{"600002"}})
	createGeo(organization.GeographyInput{ID: thirdCity, ParentID: thirdState, Kind: "CITY", Code: "THIRD", Name: "Third city", PostalCodes: []string{"600003"}})
	registry, _ := classifiedgeo.NewService(admin, clock)
	districtID := uuid.NewString()
	for _, entry := range []struct {
		action, target string
		input          any
	}{
		{classifiedgeo.CreateArea, districtID, classifiedgeo.AreaInput{ID: districtID, ParentID: originState, Kind: "DISTRICT", Code: "ORIGIN", Name: "Origin district"}},
		{classifiedgeo.AssignDistrict, originCity, classifiedgeo.DistrictInput{CityID: originCity, DistrictID: districtID}},
	} {
		raw, _ := json.Marshal(entry.input)
		if err := registry.Apply(ctx, classifiedgeo.Authorization{TenantID: tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: auth.RequestedBy, ApprovedBy: auth.ApprovedBy, Reason: auth.Reason}, entry.action, entry.target, raw); err != nil {
			t.Fatal(err)
		}
	}
	address := func(city, postal string, longitude int64) string {
		t.Helper()
		id := uuid.NewString()
		exec(`INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,line1,line2,postal_code,locality,revision,serviceable,created_at,updated_at) VALUES($1,$2,'IN',$3,'catalog.Home','Private synthetic address','',$4,'Synthetic locality',1,true,$5,$5)`, id, tenant, customer, postal, now)
		apply(commercialgeo.AttestDeliveryLocation, id, commercialgeo.DeliveryLocationInput{CustomerID: customer, AddressRevision: 1, CityID: city, Coordinates: commercialgeo.Coordinates{Longitude: longitude}, EvidenceReference: "synthetic-catalog-address", ValidUntil: now.Add(time.Hour)})
		return id
	}
	near, far := address(originCity, "600001", 0), address(originCity, "600001", 1000000)
	second, third := address(secondCity, "600002", 0), address(thirdCity, "600003", 0)
	revision := int64(1)
	reach := func(tier string, states []string) {
		t.Helper()
		apply(commercialgeo.SetVendorReach, vendor, commercialgeo.VendorReachInput{ExpectedRevision: revision, ApplicationRevision: 1, Tier: tier, CityID: originCity, Coordinates: commercialgeo.Coordinates{}, StateIDs: states, EvidenceReference: "synthetic-catalog-origin", ValidUntil: now.Add(time.Hour)})
		revision++
	}
	reach("LOCAL_BASIC", nil)
	apply(commercialgeo.SetVendorReach, nationalVendor, commercialgeo.VendorReachInput{ApplicationRevision: 1, Tier: "PAN_INDIA_DIAMOND", CityID: originCity, Coordinates: commercialgeo.Coordinates{}, EvidenceReference: "synthetic-national-origin", ValidUntil: now.Add(time.Hour)})
	categoryID := uuid.NewString()
	category := catalog.Category{ID: categoryID, Name: "Synthetic catalog"}
	insert(categoryID, "CATEGORY", 1, category)
	localItem, nationalItem := "10000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000002"
	for _, item := range []catalog.Item{
		{ID: localItem, VendorID: vendor, CategoryID: categoryID, Name: "Local repair kit", Summary: "Synthetic local item", Price: catalog.Money{10000, "INR"}, Available: true, SellerName: "Local seller", RelatedItemIDs: []string{nationalItem}},
		{ID: nationalItem, VendorID: nationalVendor, CategoryID: categoryID, Name: "National repair kit", Summary: "Synthetic national item", Price: catalog.Money{12000, "INR"}, Available: true, SellerName: "National seller", RelatedItemIDs: []string{localItem}},
	} {
		insert(item.ID, "ITEM", 1, item)
	}
	serviceID := uuid.NewString()
	exec(`INSERT INTO booking.offerings(id,tenant_id,country,provider_id,category_id,name,summary,duration_minutes,price_minor,advance_minor,currency,payment_mode,cancellation_policy_ref,reschedule_policy_ref,active,created_at,updated_at,provider_name)
		VALUES($1,$2,'IN',$3,$4,'Synthetic local service','Current service source',60,10000,1000,'INR','FULL','cancel','reschedule',true,$5,$5,'Synthetic provider')`, serviceID, tenant, vendor, categoryID, now)
	exec(`INSERT INTO booking.service_zones VALUES($1,'600001')`, serviceID)
	for _, rail := range []struct{ id, provider string }{{"local-services", vendor}, {"spoofed-services", nationalVendor}} {
		documentID := uuid.NewString()
		insert(documentID, "SERVICE_COLLECTION", 1, map[string]any{
			"document_id": documentID, "collection_id": rail.id, "title": "Synthetic service collection", "items": []map[string]any{{
				"service_id": serviceID, "provider_id": rail.provider, "title": "Local service card", "summary": "Synthetic service card", "price": catalog.Money{10000, "INR"}, "price_display": "INR 100", "trust": catalog.ServiceTrustSummary{}, "service_postal_codes": []string{"600001"}, "navigation_target": "/app/services/" + serviceID,
			}},
		})
	}
	rolePool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_catalog_runtime")
	config := rolePool.Config()
	config.MaxConns = 1
	runtime, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	repository, _ := catalog.NewPostgresRepository(runtime)
	service, _ := catalog.NewService(repository, nil, time.Minute, clock)
	if warm, err := service.Items(ctx, tenant, "IN", "", "", "", 20); err != nil || len(warm.Items) != 2 {
		t.Fatal("warm legacy cache", warm, err)
	}
	if err := service.EnableGeographicDiscovery(ctx); err != nil {
		t.Fatal(err)
	}
	app, _ := catalog.NewHandler(service)
	identityRepository, err := identity.NewPostgresRepository(integrationfixture.RuntimePool(t, ctx, root, "planext4u_identity_runtime"))
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := identity.NewSessionAuthority(identityRepository, tenant, []string{"IN"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := identity.NewJWTIssuer(identity.JWTIssuerConfig{Issuer: "https://synthetic-catalog.example", Audience: "synthetic-customer", KeyID: "catalog-test", Key: key, AccessTTL: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := gateway.NewJWTVerifier(gateway.JWTVerifierConfig{Issuer: "https://synthetic-catalog.example", Audience: "synthetic-customer", Keys: map[string]*rsa.PublicKey{"catalog-test": &key.PublicKey}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := gateway.DefaultConfig(nil)
	cfg.RequireCurrentSession, cfg.SessionAuthority, cfg.UpstreamHandler = true, sessions, app
	signed, err := gateway.NewHandler(cfg, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	mint := func(subject string) string {
		t.Helper()
		session := uuid.NewString()
		exec(`INSERT INTO identity.profiles(identity_id,updated_at) VALUES($1,$2) ON CONFLICT DO NOTHING`, subject, now)
		exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at) VALUES($1,$2,$3,'IN','synthetic-catalog-device',$2,clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp())`, session, subject, tenant)
		token, _, err := issuer.Issue(identity.Principal{Subject: subject, Session: session, TenantID: tenant, Country: "IN", Roles: []identity.Role{identity.RoleCustomer}, AuthTime: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	token := mint(customer)
	guest, _, err := issuer.Issue(identity.Principal{Subject: "guest-" + uuid.NewString(), Session: uuid.NewString(), TenantID: tenant, Country: "IN", Roles: []identity.Role{identity.RoleGuest}, AuthTime: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, address, bearer string, status int) *httptest.ResponseRecorder {
		t.Helper()
		if address != "" {
			separator := "?"
			if strings.Contains(path, "?") {
				separator = "&"
			}
			path += separator + "viewer_address_id=" + address
		}
		r := httptest.NewRequest(method, path, strings.NewReader(`{"question":"Is this item available for delivery?"}`)).WithContext(ctx)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		r.Header.Set("X-Planext4u-Subject", customer)
		r.Header.Set("X-Planext4u-Tenant", tenant)
		r.Header.Set("Idempotency-Key", "catalog-question-original-0001")
		w := httptest.NewRecorder()
		signed.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s got %d want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		if status == 200 || status == 201 {
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("geographic response can be cached", w.Header())
			}
		}
		return w
	}
	get := func(path, address string) *httptest.ResponseRecorder {
		return request(http.MethodGet, path, address, token, 200)
	}
	if w := request(http.MethodGet, "/v1/home", "", guest, 200); strings.Contains(w.Body.String(), localItem) || !strings.Contains(w.Body.String(), `"discovery_location_required":true`) {
		t.Fatal("guest home exposed vendors", w.Body.String())
	}
	if w := get("/v1/catalog/locations", ""); !strings.Contains(w.Body.String(), near) || strings.Contains(w.Body.String(), "Private synthetic address") {
		t.Fatal("saved locations", w.Body.String())
	}
	if w := get("/v1/catalog/items?limit=1", far); strings.Contains(w.Body.String(), localItem) || !strings.Contains(w.Body.String(), nationalItem) {
		t.Fatal("filter did not precede pagination", w.Body.String())
	}
	request(http.MethodGet, "/v1/catalog/items/"+localItem, far, token, 404)
	if w := get("/v1/catalog/suggestions?q=Local", far); strings.Contains(w.Body.String(), localItem) {
		t.Fatal("suggestion leaked local item", w.Body.String())
	}
	if w := get("/v1/home?postal_code=600001", near); !strings.Contains(w.Body.String(), localItem) || !strings.Contains(w.Body.String(), serviceID) {
		t.Fatal("eligible home omitted products or services", w.Body.String())
	}
	var home catalog.Home
	if err := json.Unmarshal(get("/v1/home?postal_code=600001", near).Body.Bytes(), &home); err != nil || len(home.ServiceCollections["local-services"].Items) != 1 || len(home.ServiceCollections["spoofed-services"].Items) != 0 {
		t.Fatal("current provider binding was bypassed", home, err)
	}
	if _, exists := home.ServiceCollections["spoofed-services"]; exists {
		t.Fatal("empty filtered collection violates the Home response contract")
	}
	exec(`UPDATE booking.offerings SET active=false WHERE id=$1`, serviceID)
	home = catalog.Home{}
	if err := json.Unmarshal(get("/v1/home?postal_code=600001", near).Body.Bytes(), &home); err != nil || len(home.ServiceCollections["local-services"].Items) != 0 {
		t.Fatal("inactive offering returned in a Home collection", home, err)
	}
	exec(`UPDATE booking.offerings SET active=true WHERE id=$1`, serviceID)
	home = catalog.Home{}
	if err := json.Unmarshal(get("/v1/home?postal_code=600001", far).Body.Bytes(), &home); err != nil || len(home.ServiceCollections["local-services"].Items) != 0 || len(home.ServiceCollections["spoofed-services"].Items) != 0 {
		t.Fatal("home service bypass", home, err)
	}
	first := request(http.MethodPost, "/v1/catalog/items/"+localItem+"/questions", near, token, 201)
	replay := request(http.MethodPost, "/v1/catalog/items/"+localItem+"/questions", near, token, 201)
	var initial, recovered catalog.Question
	if json.Unmarshal(first.Body.Bytes(), &initial) != nil || json.Unmarshal(replay.Body.Bytes(), &recovered) != nil || initial.ID == "" || initial.ID != recovered.ID {
		t.Fatal("question replay changed identity")
	}
	request(http.MethodPost, "/v1/catalog/items/"+localItem+"/questions", far, token, 404)
	for _, tc := range []struct {
		tier, yes, no string
		states        []string
	}{
		{"LOCAL_BASIC", near, far, nil}, {"LOCAL_STANDARD", near, far, nil}, {"LOCAL_PREMIUM", near, far, nil},
		{"PAN_INDIA_BRONZE", near, second, nil}, {"PAN_INDIA_SILVER", near, second, nil}, {"PAN_INDIA_GOLD", second, third, nil},
		{"PAN_INDIA_PLATINUM", second, third, []string{originState, secondState}}, {"PAN_INDIA_DIAMOND", third, "", nil},
	} {
		t.Run(tc.tier, func(t *testing.T) {
			reach(tc.tier, tc.states)
			if !strings.Contains(get("/v1/catalog/items", tc.yes).Body.String(), localItem) {
				t.Fatal("eligible tier item absent")
			}
			if tc.no != "" && strings.Contains(get("/v1/catalog/items", tc.no).Body.String(), localItem) {
				t.Fatal("ineligible tier item exposed")
			}
		})
	}
	apply(commercialgeo.RevokeVendorReach, vendor, commercialgeo.RevokeInput{ExpectedRevision: revision})
	if w := get("/v1/catalog/items", near); strings.Contains(w.Body.String(), localItem) {
		t.Fatal("revoked vendor returned from cache", w.Body.String())
	}
	request(http.MethodGet, "/v1/catalog/items/"+localItem, near, token, 404)
	other := uuid.NewString()
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, other, tenant, now)
	exec(`INSERT INTO identity.identity_roles VALUES($1,'CUSTOMER',$2)`, other, now)
	request(http.MethodGet, "/v1/catalog/items", near, mint(other), 422)
	exec(`REVOKE SELECT ON configuration.vendor_geographic_reach FROM planext4u_catalog_runtime`)
	request(http.MethodGet, "/v1/catalog/items", near, token, 503)
	if err := repository.Ready(ctx); err == nil {
		t.Fatal("readiness missed geographic grant outage")
	}
	exec(`GRANT SELECT ON configuration.vendor_geographic_reach TO planext4u_catalog_runtime`)
	get("/v1/catalog/items", near)
	var questions int
	if err := root.QueryRow(ctx, `SELECT count(*) FROM catalog.customer_questions WHERE tenant_id=$1`, tenant).Scan(&questions); err != nil || questions != 1 {
		t.Fatal("question command duplicated", questions, err)
	}
	t.Run("read-contract-migration-roundtrip", func(t *testing.T) {
		migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
		if migrationRoot == "" {
			migrationRoot = "../../migrations"
		}
		all, err := migrations.Discover(migrationRoot)
		if err != nil {
			t.Fatal(err)
		}
		var selected []migrations.Migration
		for _, migration := range all {
			if strings.HasPrefix(migration.Name, "catalog_geographic_") || migration.Name == "catalog_service_discovery_reader" {
				selected = append(selected, migration)
			}
		}
		if len(selected) != 5 {
			t.Fatal("missing discovery migration pairs", len(selected))
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		var before, after string
		const inventory = `SELECT jsonb_build_array(
			(SELECT jsonb_agg(to_jsonb(c) ORDER BY id) FROM catalog.items c WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(q) ORDER BY id) FROM catalog.customer_questions q WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(o) ORDER BY id) FROM booking.offerings o WHERE tenant_id=$1))::text`
		if err := tx.QueryRow(ctx, inventory, tenant).Scan(&before); err != nil {
			t.Fatal(err)
		}
		for i := len(selected) - 1; i >= 0; i-- {
			if _, err = tx.Exec(ctx, selected[i].Down); err != nil {
				t.Fatal(err)
			}
		}
		var granted bool
		if err = tx.QueryRow(ctx, `SELECT has_table_privilege('planext4u_catalog_runtime','configuration.vendor_geographic_reach','SELECT')`).Scan(&granted); err != nil || granted {
			t.Fatal("rollback retained discovery grant", err)
		}
		for _, migration := range selected {
			if _, err = tx.Exec(ctx, migration.Up); err != nil {
				t.Fatal(err)
			}
		}
		if err = tx.QueryRow(ctx, inventory, tenant).Scan(&after); err != nil || after != before {
			t.Fatal("read migrations changed source records", err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = repository.Ready(ctx); err != nil {
			t.Fatal("restored discovery readiness", err)
		}
	})
	t.Log("signed Catalog and Home enforced all eight tiers, current offerings and one exact question on a one-connection owner pool")
}
