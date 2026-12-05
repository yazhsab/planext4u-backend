//go:build integration

package qcommerce

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/catalog"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/organization"
)

func TestPostgresQcommerceRoutesPhysicalStockWithoutOversellOrPoolLeakage(t *testing.T) {
	raw := os.Getenv("QCOMMERCE_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("QCOMMERCE_DATABASE_TEST_URL is not set")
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
	admin, commerce, stockPool := poolFor("planext4u_admin_runtime"), poolFor("planext4u_commerce_runtime"), poolFor("planext4u_inventory_runtime")
	var clock atomic.Int64
	clock.Store(time.Now().UTC().UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	service, _ := NewService(admin, now)
	read, _ := NewService(commerce, now)
	stockService, _ := inventory.NewPostgresService(stockPool, now)
	geo, _ := commercialgeo.NewService(admin, now)
	if e = read.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	tenant, vendor, customer, riderID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	scope := commercialgeo.Scope{TenantID: tenant, Country: "IN", CustomerID: customer}
	invScope := inventory.Scope{TenantID: tenant, Country: "IN"}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := owner.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	for i, subject := range []string{vendor, customer, riderID} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, subject, tenant, now())
		role := []string{"VENDOR", "CUSTOMER", "RIDER"}[i]
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,$2,$3)`, subject, role, now())
	}
	exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Stock fixture vendor','PRODUCT','Contact',true,$4,$4)`, uuid.NewString(), tenant, vendor, now())
	exec(`INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Fixture rider','***1234','BIKE','SYNTHETIC','synthetic-verified-bank','VERIFIED',ARRAY['600001'],2,'[]',$4,$4)`, uuid.NewString(), tenant, riderID, now())
	org, _ := organization.NewService(admin, now)
	a := Authorization{TenantID: tenant, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independently verified warehouse acceptance fixture"}
	oa := organization.Authorization{TenantID: tenant, Country: "IN", RequestedBy: a.RequestedBy, ApprovedBy: a.ApprovedBy, Reason: a.Reason, GlobalAuthority: true}
	orgApply := func(id string, in organization.GeographyInput) {
		t.Helper()
		oa.ChangeID = uuid.NewString()
		b, _ := json.Marshal(in)
		if e = org.Apply(ctx, oa, organization.CreateGeography, id, b); e != nil {
			t.Fatal(e)
		}
	}
	hq, country, state, city := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	orgApply(hq, organization.GeographyInput{ID: hq, Kind: "HQ", Name: "HQ"})
	orgApply(country, organization.GeographyInput{ID: country, Kind: "COUNTRY", Code: "IN", ParentID: hq, Name: "India"})
	orgApply(state, organization.GeographyInput{ID: state, Kind: "STATE", Code: "TN", ParentID: country, Name: "Tamil Nadu", ZoneCode: "SOUTH"})
	orgApply(city, organization.GeographyInput{ID: city, Kind: "CITY", Code: "CHENNAI", ParentID: state, Name: "Chennai district", PostalCodes: []string{"600001"}})
	address := uuid.NewString()
	exec(`INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,line1,postal_code,locality,active,serviceable,revision,created_at,updated_at,latitude,longitude) VALUES($1,$2,'IN',$3,'Home','Fixture private street','600001','Chennai',true,true,1,$4,$4,89,179)`, address, tenant, customer, now())
	ga := commercialgeo.Authorization{TenantID: tenant, Country: "IN", RequestedBy: a.RequestedBy, ApprovedBy: a.ApprovedBy, Reason: a.Reason}
	geoApply := func(action, id string, in any) {
		t.Helper()
		ga.ChangeID = uuid.NewString()
		b, _ := json.Marshal(in)
		if e = geo.Apply(ctx, ga, action, id, b); e != nil {
			t.Fatal(e)
		}
	}
	geoApply(commercialgeo.SetVendorReach, vendor, commercialgeo.VendorReachInput{ApplicationRevision: 1, Tier: "PAN_INDIA_DIAMOND", CityID: city, Coordinates: commercialgeo.Coordinates{}, EvidenceReference: "fieldvisit:verified-source", ValidUntil: now().Add(24 * time.Hour)})
	geoApply(commercialgeo.AttestDeliveryLocation, address, commercialgeo.DeliveryLocationInput{CustomerID: customer, AddressRevision: 1, CityID: city, Coordinates: commercialgeo.Coordinates{Longitude: 3000}, EvidenceReference: "geocoder:verified-destination", ValidUntil: now().Add(24 * time.Hour)})
	decision, e := geo.Resolve(ctx, scope, vendor, address, "PAN_INDIA_DIAMOND", commercialgeo.Version)
	if e != nil {
		t.Fatal(e)
	}
	decisions := []commercialgeo.Decision{decision}
	va, vb, itemID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	item := catalog.Item{ID: itemID, VendorID: vendor, Available: true, Variants: []catalog.Variant{{ID: va, Available: true, Price: catalog.Money{AmountMinor: 1000, Currency: "INR"}}, {ID: vb, Available: true, Price: catalog.Money{AmountMinor: 2000, Currency: "INR"}}}}
	itemJSON, _ := json.Marshal(item)
	exec(`INSERT INTO catalog.items(id,tenant_id,country,kind,title,status,version,updated_at) VALUES($1,$2,'IN','ITEM',$3,'PUBLISHED',1,$4)`, itemID, tenant, itemJSON, now())
	for _, v := range []string{va, vb} {
		exec(`INSERT INTO inventory.stock(tenant_id,country,variant_id,available_quantity,revision,updated_at) VALUES($1,'IN',$2,99,1,$3)`, tenant, v, now())
	}
	apply := func(action, target string, in any) Authorization {
		t.Helper()
		auth := a
		auth.ChangeID = uuid.NewString()
		b, _ := json.Marshal(in)
		if e = service.Apply(ctx, auth, action, target, b); e != nil {
			t.Fatalf("%s: %v", action, e)
		}
		return auth
	}
	reject := func(action, target string, in any, want error) {
		t.Helper()
		auth := a
		auth.ChangeID = uuid.NewString()
		b, _ := json.Marshal(in)
		if e = service.Apply(ctx, auth, action, target, b); !errors.Is(e, want) {
			t.Fatalf("%s want %v got %v", action, want, e)
		}
	}
	warehouse, hubA, hubB := uuid.NewString(), uuid.NewString(), uuid.NewString()
	facilityInput := func(kind, parent string, lon int64, riders []string) FacilityInput {
		return FacilityInput{Kind: kind, ParentID: parent, Name: "Verified stock facility", CityID: city, Coordinates: commercialgeo.Coordinates{Longitude: lon}, RadiusMeters: 1000, PostalCodes: []string{"600001"}, RiderIDs: riders, EvidenceReference: "fieldvisit:warehouse-evidence", ValidUntil: now().Add(24 * time.Hour), Active: true}
	}
	wIn, aIn, bIn := facilityInput("WAREHOUSE", "", 0, nil), facilityInput("MICRO_HUB", warehouse, 1000, []string{riderID}), facilityInput("MICRO_HUB", warehouse, 2000, []string{riderID})
	apply(SetFacility, warehouse, wIn)
	apply(SetFacility, hubA, aIn)
	apply(SetFacility, hubB, bIn)
	receive := ReceiveInput{Reference: "receiving:synthetic-bill-0001", Lines: []inventory.Line{{VariantID: va, Quantity: 10}, {VariantID: vb, Quantity: 10}}}
	receipt := apply(ReceiveStock, warehouse, receive)
	b, _ := json.Marshal(receive)
	if e = service.Apply(ctx, receipt, ReceiveStock, warehouse, b); e != nil {
		t.Fatal(e)
	}
	reject(ReceiveStock, warehouse, receive, ErrConflict)
	apply(TransferStock, warehouse, TransferInput{Reference: "transfer:warehouse-hub-a", DestinationID: hubA, Lines: []inventory.Line{{VariantID: va, Quantity: 3}, {VariantID: vb, Quantity: 3}}})
	apply(TransferStock, warehouse, TransferInput{Reference: "transfer:warehouse-hub-b-partial", DestinationID: hubB, Lines: []inventory.Line{{VariantID: va, Quantity: 1}}})
	basket := []inventory.Line{{VariantID: va, Quantity: 1}, {VariantID: vb, Quantity: 1}}
	route, e := read.ResolveRoute(ctx, scope, decisions, basket)
	if e != nil || route.Facility.ID != hubA {
		t.Fatalf("nearest complete basket: %s %v", route.Facility.ID, e)
	}
	apply(TransferStock, warehouse, TransferInput{Reference: "transfer:warehouse-hub-b-complete", DestinationID: hubB, Lines: basket})
	route, e = read.ResolveRoute(ctx, scope, decisions, basket)
	if e != nil || route.Facility.ID != hubB {
		t.Fatalf("nearest stocked hub: %s %v", route.Facility.ID, e)
	}
	validate := func(r Route) error {
		tx, e := commerce.Begin(ctx)
		if e != nil {
			return e
		}
		defer tx.Rollback(ctx)
		if e = read.ValidateInTransaction(ctx, tx, scope, r); e != nil {
			return e
		}
		return tx.Commit(ctx)
	}
	if e = validate(route); e != nil {
		t.Fatal(e)
	}
	tampered := route
	tampered.DistanceMeters++
	if e = validate(tampered); !errors.Is(e, ErrConflict) {
		t.Fatalf("tampered route: %v", e)
	}
	// Concurrent holds compete for the actual limited hub pool, while the
	// unrelated vendor-managed pool cannot increase the number of winners.
	var wg sync.WaitGroup
	wins := make(chan inventory.Reservation, 8)
	fail := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, _, e := stockService.ReserveAtFacility(invScope, "qcommerce-reserve-"+uuid.NewString(), uuid.NewString(), hubB, 1, basket, now().Add(time.Minute))
			if e == nil {
				wins <- v
			} else if !errors.Is(e, inventory.ErrInsufficientStock) {
				fail <- e
			}
		}()
	}
	wg.Wait()
	close(wins)
	close(fail)
	for e := range fail {
		t.Fatal(e)
	}
	if len(wins) != 1 {
		t.Fatalf("oversold or ignored physical stock: %d", len(wins))
	}
	winner := <-wins
	if winner.FacilityID != hubB {
		t.Fatal("source facility lost")
	}
	restartedStock, _ := inventory.NewPostgresService(stockPool, now)
	if _, e = restartedStock.Release(invScope, winner.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = restartedStock.Release(invScope, winner.ID); e != nil {
		t.Fatal(e)
	}
	reserved, _, e := restartedStock.ReserveAtFacility(invScope, "qcommerce-commit-and-returns", uuid.NewString(), hubB, 1, basket, now().Add(time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = restartedStock.Commit(invScope, reserved.ID); e != nil {
		t.Fatal(e)
	}
	if _, _, e = restartedStock.Restock(invScope, "qcommerce-return-one-a", reserved.ID, []inventory.Line{{VariantID: va, Quantity: 1}}); e != nil {
		t.Fatal(e)
	}
	if _, _, e = restartedStock.Restock(invScope, "qcommerce-return-one-a", reserved.ID, []inventory.Line{{VariantID: va, Quantity: 1}}); e != nil {
		t.Fatal(e)
	}
	if _, _, e = restartedStock.Restock(invScope, "qcommerce-return-extra-a", reserved.ID, []inventory.Line{{VariantID: va, Quantity: 1}}); !errors.Is(e, inventory.ErrInvalidTransition) {
		t.Fatalf("unbounded cumulative return: %v", e)
	}
	if _, _, e = restartedStock.Restock(invScope, "qcommerce-return-one-b", reserved.ID, []inventory.Line{{VariantID: vb, Quantity: 1}}); e != nil {
		t.Fatal(e)
	}
	expired, _, e := restartedStock.ReserveAtFacility(invScope, "qcommerce-expire-to-origin", uuid.NewString(), hubB, 1, basket, now().Add(time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	clock.Add(int64(2 * time.Minute))
	if n := restartedStock.Expire(); n != 1 {
		t.Fatalf("expiry count %d", n)
	}
	v, e := restartedStock.Get(invScope, expired.ID)
	if e != nil || v.State != inventory.StateReleased || v.FacilityID != hubB {
		t.Fatalf("expiry origin: %#v %v", v, e)
	}
	for _, v := range []string{va, vb} {
		n, e := stockService.Available(invScope, v)
		if e != nil || n != 99 {
			t.Fatalf("vendor stock pool changed: %d %v", n, e)
		}
	}
	reject(TransferStock, hubB, TransferInput{Reference: "transfer:overdraw-rejected", DestinationID: warehouse, Lines: []inventory.Line{{VariantID: vb, Quantity: 2}}}, ErrUnavailable)
	// Metadata/revocation cannot race the persisted placement authorization.
	route, e = read.ResolveRoute(ctx, scope, decisions, basket)
	if e != nil {
		t.Fatal(e)
	}
	for _, mutation := range []string{`UPDATE catalog.items SET updated_at=updated_at WHERE id='` + itemID + `'`, `UPDATE fulfillment.rider_profiles SET updated_at=updated_at WHERE rider_identity_id='` + riderID + `'`} {
		tx, e := commerce.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if e = read.ValidateInTransaction(ctx, tx, scope, route); e != nil {
			tx.Rollback(ctx)
			t.Fatal(e)
		}
		done := make(chan error, 1)
		go func() { _, e := owner.Exec(ctx, mutation); done <- e }()
		select {
		case e := <-done:
			tx.Rollback(ctx)
			t.Fatalf("source raced route authorization: %v", e)
		case <-time.After(100 * time.Millisecond):
		}
		tx.Commit(ctx)
		if e = <-done; e != nil {
			t.Fatal(e)
		}
	}
	bIn.ExpectedRevision = 1
	bIn.Name = "Verified renamed micro hub"
	apply(SetFacility, hubB, bIn)
	if e = validate(route); !errors.Is(e, ErrConflict) {
		t.Fatalf("stale facility: %v", e)
	}
	if _, _, e = stockService.ReserveAtFacility(invScope, "stale-quoted-pickup-location", uuid.NewString(), hubB, 1, basket, now().Add(time.Minute)); !errors.Is(e, inventory.ErrInvalidTransition) {
		t.Fatalf("silently used edited pickup: %v", e)
	}
	route, e = read.ResolveRoute(ctx, scope, decisions, basket)
	if e != nil {
		t.Fatal(e)
	}
	point, e := read.AuthorizedPickup(ctx, scope, route, riderID)
	if e != nil || point != bIn.Coordinates {
		t.Fatalf("authoritative pickup: %#v %v", point, e)
	}
	if _, e = read.AuthorizedPickup(ctx, scope, route, uuid.NewString()); !errors.Is(e, ErrForbidden) {
		t.Fatalf("unassigned rider: %v", e)
	}
	fulfillmentPool := poolFor("planext4u_fulfillment_runtime")
	dispatchTx, e := fulfillmentPool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = read.AuthorizedPickupInTransaction(ctx, dispatchTx, scope, route, riderID); e != nil {
		dispatchTx.Rollback(ctx)
		t.Fatalf("restricted dispatch authority: %v", e)
	}
	dispatchTx.Commit(ctx)
	exec(`UPDATE fulfillment.rider_profiles SET zones=ARRAY['999999'] WHERE rider_identity_id=$1`, riderID)
	if _, e = read.AuthorizedPickup(ctx, scope, route, riderID); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("rider left destination postal jurisdiction: %v", e)
	}
	exec(`UPDATE fulfillment.rider_profiles SET zones=ARRAY['600001'] WHERE rider_identity_id=$1`, riderID)
	wIn.ExpectedRevision = 1
	wIn.Active = false
	apply(SetFacility, warehouse, wIn)
	if _, e = read.ResolveRoute(ctx, scope, decisions, basket); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("inactive parent warehouse: %v", e)
	}
	if _, e = read.AuthorizedPickup(ctx, scope, route, riderID); !errors.Is(e, ErrConflict) {
		t.Fatalf("dispatch ignored parent shutdown: %v", e)
	}
	wIn.ExpectedRevision = 2
	wIn.Active = true
	apply(SetFacility, warehouse, wIn)
	exec(`UPDATE fulfillment.rider_profiles SET status='SUSPENDED',revision=revision+1 WHERE rider_identity_id=$1`, riderID)
	if _, e = read.ResolveRoute(ctx, scope, decisions, basket); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("revoked dedicated rider: %v", e)
	}
	exec(`UPDATE fulfillment.rider_profiles SET status='APPROVED',revision=revision+1 WHERE rider_identity_id=$1`, riderID)
	for _, other := range []commercialgeo.Scope{{TenantID: uuid.NewString(), Country: "IN", CustomerID: customer}, {TenantID: tenant, Country: "NG", CustomerID: customer}, {TenantID: tenant, Country: "IN", CustomerID: uuid.NewString()}} {
		if _, e = read.ResolveRoute(ctx, other, decisions, basket); e == nil {
			t.Fatal("cross-scope route")
		}
	}
	if _, e = commerce.Exec(ctx, `UPDATE inventory.facilities SET active=false WHERE id=$1`, hubB); e == nil {
		t.Fatal("commerce forged facility authority")
	}
	w, e := service.Workspace(ctx, tenant, "IN")
	if e != nil || len(w.Facilities) != 3 || len(w.Stock) != 6 {
		t.Fatalf("workspace %d %d %v", len(w.Facilities), len(w.Stock), e)
	}
	for _, s := range w.Stock {
		if !s.Reconciled {
			t.Fatal("stock ledger does not reconcile")
		}
	}
	for _, m := range all {
		if m.Service == "inventory" && m.Version == 3 {
			tx, e := owner.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			_, e = tx.Exec(ctx, m.Down)
			tx.Rollback(ctx)
			if e == nil {
				t.Fatal("facility rollback discarded physical stock and governed audit receipts")
			}
		}
	}
	exec(`UPDATE inventory.facility_stock SET available_quantity=available_quantity+1 WHERE facility_id=$1 AND variant_id=$2`, hubB, va)
	if _, e = read.ResolveRoute(ctx, scope, decisions, basket); !errors.Is(e, ErrConflict) {
		t.Fatalf("silently excluded corrupt inventory: %v", e)
	}
}
