//go:build integration

package commercialgeo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/organization"
)

func TestPostgresCommercialGeoEightTiersAuthorityAndAtomicAuthorization(t *testing.T) {
	raw := os.Getenv("COMMERCIAL_GEO_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("COMMERCIAL_GEO_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	owner, e := pgxpool.New(ctx, raw)
	if e != nil {
		t.Fatal(e)
	}
	defer owner.Close()
	all, e := migrations.Discover("../../migrations")
	if e != nil {
		t.Fatal(e)
	}
	conn, e := owner.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	e = runner.Up(ctx, all, "all")
	conn.Release()
	if e != nil {
		t.Fatal(e)
	}
	poolFor := func(role string) *pgxpool.Pool {
		t.Helper()
		cfg, e := pgxpool.ParseConfig(raw)
		if e != nil {
			t.Fatal(e)
		}
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, e := c.Exec(ctx, "SET ROLE "+role); return e }
		p, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	admin := poolFor("planext4u_admin_runtime")
	commerce := poolFor("planext4u_commerce_runtime")
	now := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	service, _ := NewService(admin, func() time.Time { return now })
	read, _ := NewService(commerce, func() time.Time { return now })
	if e = read.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	tenant, vendor, customer := uuid.NewString(), uuid.NewString(), uuid.NewString()
	scope := Scope{tenant, "IN", customer}
	a := Authorization{TenantID: tenant, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent verified geocoding acceptance fixture"}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, e := owner.Exec(ctx, query, args...); e != nil {
			t.Fatal(e)
		}
	}
	// Fixture authority is installed separately from the commercialgeo service;
	// no customer-provided coordinate or supplied distance is used by Resolve.
	for _, subject := range []string{vendor, customer} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, subject, tenant, now)
	}
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'VENDOR',$3),($2,'CUSTOMER',$3)`, vendor, customer, now)
	exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Fixture vendor','PRODUCT','Fixture contact',true,$4,$4)`, uuid.NewString(), tenant, vendor, now)
	org, _ := organization.NewService(admin, func() time.Time { return now })
	oa := organization.Authorization{TenantID: tenant, Country: "IN", RequestedBy: a.RequestedBy, ApprovedBy: a.ApprovedBy, Reason: a.Reason, GlobalAuthority: true}
	orgApply := func(target string, in organization.GeographyInput) {
		t.Helper()
		oa.ChangeID = uuid.NewString()
		b, _ := json.Marshal(in)
		if e := org.Apply(ctx, oa, organization.CreateGeography, target, b); e != nil {
			t.Fatal(e)
		}
	}
	hq, country := uuid.NewString(), uuid.NewString()
	orgApply(hq, organization.GeographyInput{ID: hq, Kind: "HQ", Name: "HQ"})
	orgApply(country, organization.GeographyInput{ID: country, Kind: "COUNTRY", ParentID: hq, Name: "India", Code: "IN"})
	s1, s2, s3 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for i, state := range []string{s1, s2, s3} {
		zone := "SOUTH"
		if i == 2 {
			zone = "NORTH"
		}
		orgApply(state, organization.GeographyInput{ID: state, Kind: "STATE", ParentID: country, Code: fmt.Sprintf("STATE%d", i), Name: fmt.Sprintf("State %d", i), ZoneCode: zone})
	}
	c1, c2, c3, c4 := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for i, city := range []string{c1, c2, c3, c4} {
		state := s1
		if i == 2 {
			state = s2
		}
		if i == 3 {
			state = s3
		}
		orgApply(city, organization.GeographyInput{ID: city, Kind: "CITY", ParentID: state, Code: fmt.Sprintf("CITY%d", i), Name: fmt.Sprintf("City %d", i), PostalCodes: []string{fmt.Sprintf("60000%d", i)}})
	}
	c5 := uuid.NewString()
	orgApply(c5, organization.GeographyInput{ID: c5, Kind: "CITY", ParentID: s1, Code: "CITY4", Name: "Another city in origin district", PostalCodes: []string{"600004"}})
	districts, _ := classifiedgeo.NewService(admin, func() time.Time { return now })
	areaApply := func(action, target string, in any) {
		t.Helper()
		b, _ := json.Marshal(in)
		if e := districts.Apply(ctx, classifiedgeo.Authorization{TenantID: tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: a.RequestedBy, ApprovedBy: a.ApprovedBy, Reason: a.Reason}, action, target, b); e != nil {
			t.Fatal(e)
		}
	}
	d1, d2 := uuid.NewString(), uuid.NewString()
	areaApply(classifiedgeo.CreateArea, d1, classifiedgeo.AreaInput{ID: d1, Kind: "DISTRICT", ParentID: s1, Code: "ORIGIN_DISTRICT", Name: "Origin district"})
	areaApply(classifiedgeo.CreateArea, d2, classifiedgeo.AreaInput{ID: d2, Kind: "DISTRICT", ParentID: s1, Code: "OTHER_DISTRICT", Name: "Other district"})
	for city, districtID := range map[string]string{c1: d1, c2: d2, c5: d1} {
		areaApply(classifiedgeo.AssignDistrict, city, classifiedgeo.DistrictInput{CityID: city, DistrictID: districtID})
	}
	apply := func(action, target string, input any) Authorization {
		t.Helper()
		auth := a
		auth.ChangeID = uuid.NewString()
		b, _ := json.Marshal(input)
		if e := service.Apply(ctx, auth, action, target, b); e != nil {
			t.Fatalf("%s: %v", action, e)
		}
		return auth
	}
	reject := func(action, target string, input any, want error) {
		t.Helper()
		auth := a
		auth.ChangeID = uuid.NewString()
		b, _ := json.Marshal(input)
		if e := service.Apply(ctx, auth, action, target, b); !errors.Is(e, want) {
			t.Fatalf("%s want %v got %v", action, want, e)
		}
	}
	address := func(city string, cityIndex int, c Coordinates) string {
		t.Helper()
		id := uuid.NewString()
		exec(`INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,postal_code,locality,active,created_at,updated_at,line1,serviceable,revision,latitude,longitude) VALUES($1,$2,'IN',$3,'Home',$4,'Fixture locality',true,$5,$5,'Fixture street',true,1,89,179)`, id, tenant, customer, fmt.Sprintf("60000%d", cityIndex), now)
		apply(AttestDeliveryLocation, id, DeliveryLocationInput{CustomerID: customer, AddressRevision: 1, CityID: city, Coordinates: c, EvidenceReference: "geocoder:independent-fixture", ValidUntil: now.Add(24 * time.Hour)})
		return id
	}
	inside, outside := map[string]string{}, map[string]string{}
	for _, test := range []struct {
		tier   string
		radius float64
	}{{"LOCAL_BASIC", 2000}, {"LOCAL_STANDARD", 5000}, {"LOCAL_PREMIUM", 10000}} {
		lon := int64(test.radius / 6371008.8 * 180 / math.Pi * 1000000)
		inside[test.tier] = address(c1, 0, Coordinates{0, lon})
		outside[test.tier] = address(c1, 0, Coordinates{0, lon + 1})
	}
	sameCity := address(c1, 0, Coordinates{0, 100000})
	sameDistrict := address(c5, 4, Coordinates{0, 150000})
	sameState := address(c2, 1, Coordinates{0, 200000})
	sameZone := address(c3, 2, Coordinates{0, 300000})
	north := address(c4, 3, Coordinates{0, 400000})
	var revision int64
	setVendor := func(tier string, states []string) {
		t.Helper()
		apply(SetVendorReach, vendor, VendorReachInput{ExpectedRevision: revision, ApplicationRevision: 1, Tier: tier, CityID: c1, Coordinates: Coordinates{}, StateIDs: states, EvidenceReference: "fieldvisit:verified-origin", ValidUntil: now.Add(24 * time.Hour)})
		revision++
	}
	var latest Decision
	for _, test := range []struct {
		tier, good, bad string
		states          []string
	}{
		{"LOCAL_BASIC", inside["LOCAL_BASIC"], outside["LOCAL_BASIC"], nil}, {"LOCAL_STANDARD", inside["LOCAL_STANDARD"], outside["LOCAL_STANDARD"], nil}, {"LOCAL_PREMIUM", inside["LOCAL_PREMIUM"], outside["LOCAL_PREMIUM"], nil},
		{"PAN_INDIA_BRONZE", sameDistrict, sameState, nil}, {"PAN_INDIA_SILVER", sameState, sameZone, nil}, {"PAN_INDIA_GOLD", sameZone, north, nil}, {"PAN_INDIA_PLATINUM", sameZone, north, []string{s2, s1}}, {"PAN_INDIA_DIAMOND", north, "", nil},
	} {
		t.Run(test.tier, func(t *testing.T) {
			setVendor(test.tier, test.states)
			d, e := read.Resolve(ctx, scope, vendor, test.good, test.tier, Version)
			if e != nil || !d.Enforced || d.Fingerprint == "" {
				t.Fatalf("eligible: %#v %v", d, e)
			}
			latest = d
			if e = read.Revalidate(ctx, scope, d); e != nil {
				t.Fatal(e)
			}
			if test.bad != "" {
				if _, e = read.Resolve(ctx, scope, vendor, test.bad, test.tier, Version); !errors.Is(e, ErrIneligible) {
					t.Fatalf("outside: %v", e)
				}
			}
			if test.tier == "PAN_INDIA_BRONZE" {
				if d.VendorDistrict == nil || d.DeliveryDistrict == nil || d.VendorDistrict.ID != d1 || d.DeliveryDistrict.ID != d1 || d.Vendor.CityID == d.Delivery.CityID {
					t.Fatal("district was treated as a city alias", d)
				}
				if _, e = read.Resolve(ctx, scope, vendor, sameCity, test.tier, Version); e != nil {
					t.Fatal("same-city district mapping", e)
				}
				before, _ := json.Marshal(d)
				areaApply(classifiedgeo.AssignDistrict, c5, classifiedgeo.DistrictInput{CityID: c5, ExpectedRevision: 1})
				if _, e = read.Resolve(ctx, scope, vendor, sameDistrict, test.tier, Version); !errors.Is(e, ErrIncomplete) {
					t.Fatal("missing destination district broadened reach", e)
				}
				areaApply(classifiedgeo.AssignDistrict, c5, classifiedgeo.DistrictInput{CityID: c5, DistrictID: d1, ExpectedRevision: 2})
				if e = read.Revalidate(ctx, scope, d); !errors.Is(e, ErrConflict) {
					t.Fatal("stale district assignment quote authorized", e)
				}
				areaApply(classifiedgeo.AssignDistrict, c1, classifiedgeo.DistrictInput{CityID: c1, ExpectedRevision: 1})
				reject(SetVendorReach, vendor, VendorReachInput{ExpectedRevision: revision, ApplicationRevision: 1, Tier: test.tier, CityID: c1, Coordinates: Coordinates{}, EvidenceReference: "fieldvisit:verified-origin", ValidUntil: now.Add(time.Hour)}, ErrIncomplete)
				if _, e = read.Resolve(ctx, scope, vendor, sameCity, test.tier, Version); !errors.Is(e, ErrIncomplete) {
					t.Fatal("missing origin district broadened reach", e)
				}
				areaApply(classifiedgeo.AssignDistrict, c1, classifiedgeo.DistrictInput{CityID: c1, DistrictID: d1, ExpectedRevision: 2})
				areaApply(classifiedgeo.UpdateArea, d1, classifiedgeo.AreaUpdate{AreaID: d1, ExpectedRevision: 1, Name: "Origin district", Active: false})
				if _, e = read.Resolve(ctx, scope, vendor, sameDistrict, test.tier, Version); !errors.Is(e, ErrIncomplete) {
					t.Fatal("inactive district served", e)
				}
				areaApply(classifiedgeo.UpdateArea, d1, classifiedgeo.AreaUpdate{AreaID: d1, ExpectedRevision: 2, Name: "Origin district", Active: true})
				after, _ := json.Marshal(d)
				if string(before) != string(after) {
					t.Fatal("historical purchased district terms mutated")
				}
			}
		})
	}
	// A restart reads durable exact receipts; idempotent governed commands do not
	// create an extra revision even under concurrent delivery.
	restarted, _ := NewService(admin, func() time.Time { return now })
	if e = restarted.Revalidate(ctx, scope, latest); e != nil {
		t.Fatal(e)
	}
	input := VendorReachInput{ExpectedRevision: revision, ApplicationRevision: 1, Tier: "PAN_INDIA_DIAMOND", CityID: c1, Coordinates: Coordinates{}, EvidenceReference: "fieldvisit:verified-origin", ValidUntil: now.Add(24 * time.Hour)}
	auth := a
	auth.ChangeID = uuid.NewString()
	b, _ := json.Marshal(input)
	var wg sync.WaitGroup
	fail := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); fail <- restarted.Apply(ctx, auth, SetVendorReach, vendor, b) }()
	}
	wg.Wait()
	close(fail)
	for e := range fail {
		if e != nil {
			t.Fatal(e)
		}
	}
	revision++
	if e = read.Revalidate(ctx, scope, latest); !errors.Is(e, ErrConflict) {
		t.Fatalf("stale reach revision: %v", e)
	}
	latest, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_DIAMOND", Version)
	if e != nil {
		t.Fatal(e)
	}
	vs, e := service.LookupVendorSource(ctx, tenant, "IN", vendor)
	if e != nil || vs.ApplicationRevision != 1 || vs.VendorID != vendor {
		t.Fatalf("admin vendor source lookup: %#v %v", vs, e)
	}
	ds, e := service.LookupDeliverySource(ctx, tenant, "IN", north)
	if e != nil || ds.CustomerID != customer || ds.AddressRevision != 1 || ds.PostalCode != "600003" || ds.Locality != "Fixture locality" {
		t.Fatalf("admin delivery source lookup: %#v %v", ds, e)
	}
	if _, e = service.LookupVendorSource(ctx, tenant, "NG", vendor); !errors.Is(e, ErrIncomplete) {
		t.Fatalf("vendor lookup country isolation: %v", e)
	}
	if _, e = service.LookupDeliverySource(ctx, uuid.NewString(), "IN", north); !errors.Is(e, ErrIncomplete) {
		t.Fatalf("address lookup tenant isolation: %v", e)
	}
	tampered := latest
	tampered.DistanceMeters++
	if e = read.Revalidate(ctx, scope, tampered); !errors.Is(e, ErrConflict) {
		t.Fatalf("tampered evidence: %v", e)
	}
	tx, e := commerce.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = read.ValidateInTransaction(ctx, tx, scope, []Decision{latest, tampered}); !errors.Is(e, ErrConflict) {
		tx.Rollback(ctx)
		t.Fatalf("duplicate tampered evidence: %v", e)
	}
	tx.Rollback(ctx)
	if _, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_GOLD", Version); !errors.Is(e, ErrConflict) {
		t.Fatalf("line tier mismatch: %v", e)
	}
	for _, other := range []Scope{{uuid.NewString(), "IN", customer}, {tenant, "NG", customer}, {tenant, "IN", uuid.NewString()}} {
		if _, e = read.Resolve(ctx, other, vendor, north, "PAN_INDIA_DIAMOND", Version); !errors.Is(e, ErrIncomplete) {
			t.Fatalf("scope isolation: %v", e)
		}
	}
	if d, e := read.Resolve(ctx, scope, vendor, uuid.NewString(), "LEGACY", "legacy-v1"); e != nil || d.Enforced {
		t.Fatalf("legacy preservation: %#v %v", d, e)
	}
	reject(SetVendorReach, vendor, VendorReachInput{ExpectedRevision: revision, ApplicationRevision: 2, Tier: "PAN_INDIA_DIAMOND", CityID: c1, Coordinates: Coordinates{}, EvidenceReference: "fieldvisit:verified-origin", ValidUntil: now.Add(time.Hour)}, ErrConflict)
	reject(SetVendorReach, vendor, VendorReachInput{ExpectedRevision: revision, ApplicationRevision: 1, Tier: "PAN_INDIA_PLATINUM", CityID: c1, StateIDs: []string{s2, s3}, Coordinates: Coordinates{}, EvidenceReference: "fieldvisit:verified-origin", ValidUntil: now.Add(time.Hour)}, ErrInvalid)
	reject(AttestDeliveryLocation, north, DeliveryLocationInput{ExpectedRevision: 1, CustomerID: customer, AddressRevision: 1, CityID: c1, Coordinates: Coordinates{}, EvidenceReference: "geocoder:mismatched-postal", ValidUntil: now.Add(time.Hour)}, ErrIncomplete)
	// No runtime customer can write a fake attestation directly.
	if _, e = commerce.Exec(ctx, `UPDATE configuration.vendor_geographic_reach SET active=false WHERE tenant_id=$1`, tenant); e == nil {
		t.Fatal("commerce runtime can forge geographic authority")
	}
	// Every mutable source participates in the authorization transaction lock.
	for _, mutation := range []string{
		`UPDATE commerce.customer_addresses SET line1=line1 WHERE id='` + north + `'`,
		`UPDATE supply.vendor_applications SET business_name=business_name WHERE vendor_identity_id='` + vendor + `'`,
		`UPDATE identity.identities SET disabled_at=disabled_at WHERE id='` + customer + `'`,
		`UPDATE identity.identity_roles SET granted_at=granted_at WHERE identity_id='` + vendor + `'`,
		`UPDATE configuration.geography_nodes SET name=name WHERE id='` + c1 + `'`,
		`UPDATE configuration.geography_postal_codes SET postal_code=postal_code WHERE tenant_id='` + tenant + `' AND country='IN' AND postal_code='600003'`,
		`UPDATE configuration.vendor_geographic_reach SET active=active WHERE tenant_id='` + tenant + `' AND vendor_id='` + vendor + `'`,
		`UPDATE configuration.delivery_geographic_locations SET active=active WHERE tenant_id='` + tenant + `' AND address_id='` + north + `'`,
		`UPDATE configuration.geography_areas SET name=name WHERE id='` + d1 + `'`,
		`UPDATE configuration.city_district_assignments SET district_id=district_id WHERE tenant_id='` + tenant + `' AND city_id='` + c1 + `'`,
	} {
		tx, e := commerce.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if e = read.ValidateInTransaction(ctx, tx, scope, []Decision{latest}); e != nil {
			tx.Rollback(ctx)
			t.Fatal(e)
		}
		done := make(chan error, 1)
		go func() { _, e := owner.Exec(ctx, mutation); done <- e }()
		select {
		case e := <-done:
			tx.Rollback(ctx)
			t.Fatalf("source mutation raced authorization: %v", e)
		case <-time.After(100 * time.Millisecond):
		}
		if e = tx.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		if e = <-done; e != nil {
			t.Fatal(e)
		}
	}
	if _, e = owner.Exec(ctx, `UPDATE configuration.geography_areas SET tenant_id=$2 WHERE id=$1`, d1, uuid.NewString()); e == nil {
		t.Fatal("geographic scope moved under only an old-tenant lock")
	}
	// Organization reparenting/metadata mutations share the other lock and
	// invalidate a quote's exact ancestry revisions without changing its price.
	tx, e = commerce.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = read.ValidateInTransaction(ctx, tx, scope, []Decision{latest}); e != nil {
		tx.Rollback(ctx)
		t.Fatal(e)
	}
	orgDone := make(chan error, 1)
	go func() {
		auth := oa
		auth.ChangeID = uuid.NewString()
		b, _ := json.Marshal(organization.GeographyUpdate{NodeID: s3, ExpectedRevision: 1, Name: "Revised north state", ZoneCode: "NORTH"})
		orgDone <- org.Apply(ctx, auth, organization.UpdateGeography, s3, b)
	}()
	select {
	case e := <-orgDone:
		tx.Rollback(ctx)
		t.Fatalf("organization mutation raced authorization: %v", e)
	case <-time.After(100 * time.Millisecond):
	}
	tx.Commit(ctx)
	if e = <-orgDone; e != nil {
		t.Fatal(e)
	}
	if e = read.Revalidate(ctx, scope, latest); !errors.Is(e, ErrConflict) {
		t.Fatalf("ancestry revision stale: %v", e)
	}
	latest, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_DIAMOND", Version)
	if e != nil {
		t.Fatal(e)
	}
	tx, e = commerce.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if e != nil {
		t.Fatal(e)
	}
	if e = read.ValidateInTransaction(ctx, tx, scope, []Decision{latest}); !errors.Is(e, ErrInvalid) {
		tx.Rollback(ctx)
		t.Fatalf("stale transaction snapshot permitted: %v", e)
	}
	tx.Rollback(ctx)
	// Address content changes invalidate evidence even if a faulty source writer
	// forgot to increment its revision; client coordinates never broaden reach.
	exec(`UPDATE commerce.customer_addresses SET latitude=0,longitude=0 WHERE id=$1`, north)
	if _, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_DIAMOND", Version); !errors.Is(e, ErrConflict) {
		t.Fatalf("stale address content: %v", e)
	}
	apply(AttestDeliveryLocation, north, DeliveryLocationInput{ExpectedRevision: 1, CustomerID: customer, AddressRevision: 1, CityID: c4, Coordinates: Coordinates{0, 400000}, EvidenceReference: "geocoder:reverified-address", ValidUntil: now.Add(time.Hour)})
	latest, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_DIAMOND", Version)
	if e != nil {
		t.Fatal(e)
	}
	exec(`UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, vendor, now)
	if _, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_DIAMOND", Version); !errors.Is(e, ErrIncomplete) {
		t.Fatalf("disabled vendor: %v", e)
	}
	exec(`UPDATE identity.identities SET disabled_at=NULL WHERE id=$1`, vendor)
	exec(`DELETE FROM identity.identity_roles WHERE identity_id=$1 AND role='VENDOR'`, vendor)
	if _, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_DIAMOND", Version); !errors.Is(e, ErrIncomplete) {
		t.Fatalf("revoked vendor operational role: %v", e)
	}
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'VENDOR',$2)`, vendor, now)
	exec(`INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,revision,enrolled_at,status_changed_at,updated_at) VALUES($1,'IN',$2,ARRAY['RETAILER_OWNER'],'RETAILER_OWNER','REGISTERED',1,$3,$3,$3)`, tenant, vendor, now)
	if _, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_DIAMOND", Version); !errors.Is(e, ErrIncomplete) {
		t.Fatalf("registered vendor lifecycle: %v", e)
	}
	exec(`UPDATE identity.participant_profiles SET status='ONLINE' WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, tenant, vendor)
	if _, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_DIAMOND", Version); e != nil {
		t.Fatalf("verified online lifecycle: %v", e)
	}
	apply(RevokeVendorReach, vendor, RevokeInput{revision})
	revision++
	if _, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_DIAMOND", Version); !errors.Is(e, ErrIncomplete) {
		t.Fatalf("revoked reach: %v", e)
	}
	setVendor("PAN_INDIA_DIAMOND", nil)
	apply(RevokeDeliveryLocation, north, RevokeInput{2})
	if _, e = read.Resolve(ctx, scope, vendor, north, "PAN_INDIA_DIAMOND", Version); !errors.Is(e, ErrIncomplete) {
		t.Fatalf("revoked address: %v", e)
	}
	w, e := service.Workspace(ctx, tenant, "IN")
	if e != nil || len(w.VendorReach) != 1 || len(w.DeliveryLocations) != 11 || len(w.Tiers) != 8 {
		t.Fatalf("workspace counts v=%d d=%d tiers=%d err=%v", len(w.VendorReach), len(w.DeliveryLocations), len(w.Tiers), e)
	}
	w, e = service.Workspace(ctx, tenant, "NG")
	if e != nil || len(w.VendorReach) != 0 || len(w.DeliveryLocations) != 0 {
		t.Fatal("workspace country isolation", e)
	}
	// An additive migration must not erase independently approved audit history.
	for _, m := range all {
		if m.Service == "configuration" && m.Version == 7 {
			tx, e := owner.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			_, e = tx.Exec(ctx, m.Down)
			tx.Rollback(ctx)
			if e == nil {
				t.Fatal("commercial geography rollback erased governed receipts")
			}
		}
	}
	now = now.Add(48 * time.Hour)
	if _, e = read.Resolve(ctx, scope, vendor, sameCity, "PAN_INDIA_DIAMOND", Version); !errors.Is(e, ErrIncomplete) {
		t.Fatalf("expired authority: %v", e)
	}
}
