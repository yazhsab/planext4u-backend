//go:build integration

package localverticals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/organization"
)

type classifiedBusinessFixture struct {
	t                       *testing.T
	ctx                     context.Context
	root, admin, runtime    *pgxpool.Pool
	s                       *PostgresService
	geo                     *commercialgeo.Service
	org                     *organization.Service
	registry                *classifiedgeo.Service
	now                     time.Time
	buyer, personal, vendor Actor
	states, cities          []string
	addresses               map[string]string
	ad                      ClassifiedListing
	reachRevision           int64
}

func newClassifiedBusinessFixture(t *testing.T) *classifiedBusinessFixture {
	t.Helper()
	dsn := os.Getenv("CLASSIFIED_BUSINESS_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CLASSIFIED_BUSINESS_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	root, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(root.Close)
	path := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if path == "" {
		path = "../../migrations"
	}
	all, err := migrations.Discover(path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	err = runner.Up(ctx, all, "all")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	f := &classifiedBusinessFixture{t: t, ctx: ctx, root: root, now: time.Now().UTC().Truncate(time.Microsecond), addresses: map[string]string{}}
	pool := func(role string) *pgxpool.Pool {
		cfg := root.Config()
		cfg.MaxConns, cfg.MinConns = 1, 0
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
			return err
		}
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	f.admin, f.runtime = pool("planext4u_admin_runtime"), pool("planext4u_local_verticals_runtime")
	tenant := uuid.NewString()
	f.buyer = Actor{TenantID: tenant, Country: "IN", Subject: uuid.NewString(), Roles: []string{"CUSTOMER"}}
	f.personal = f.buyer
	f.personal.Subject = uuid.NewString()
	f.vendor = f.buyer
	f.vendor.Subject = uuid.NewString()
	f.vendor.Roles = []string{"CUSTOMER", "VENDOR"}
	for _, actor := range []Actor{f.buyer, f.personal, f.vendor} {
		f.exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'synthetic-classified-business',$1,$3)`, actor.Subject, tenant, f.now.Add(-60*24*time.Hour))
		f.exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'CUSTOMER',$2)`, actor.Subject, f.now)
	}
	f.exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'VENDOR',$2)`, f.vendor.Subject, f.now)
	// Isolated owner-local source facts; these are not live merchant approvals,
	// bank verification, real GPS, or evidence of real delivery availability.
	f.exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Synthetic business','PRODUCT','Synthetic contact',true,$4,$4)`, uuid.NewString(), tenant, f.vendor.Subject, f.now)
	f.exec(`INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,revision,enrolled_at,status_changed_at,updated_at) VALUES($1,'IN',$2,ARRAY['RETAILER_OWNER'],'RETAILER_OWNER','ONLINE',1,$3,$3,$3)`, tenant, f.vendor.Subject, f.now)
	clock := func() time.Time { return f.now }
	f.geo, _ = commercialgeo.NewService(f.admin, clock)
	f.org, _ = organization.NewService(f.admin, clock)
	f.registry, _ = classifiedgeo.NewService(f.admin, clock)
	hq, nation := uuid.NewString(), uuid.NewString()
	f.organization(hq, organization.GeographyInput{ID: hq, Kind: "HQ", Name: "Synthetic headquarters"})
	f.organization(nation, organization.GeographyInput{ID: nation, ParentID: hq, Kind: "COUNTRY", Code: "IN", Name: "India"})
	for i := 0; i < 3; i++ {
		id := uuid.NewString()
		f.states = append(f.states, id)
		zone := "SOUTH"
		if i == 2 {
			zone = "NORTH"
		}
		f.organization(id, organization.GeographyInput{ID: id, ParentID: nation, Kind: "STATE", Code: fmt.Sprintf("SYNTHETIC_STATE_%d", i), Name: fmt.Sprintf("Synthetic state %d", i), ZoneCode: zone})
	}
	for i, state := range []string{f.states[0], f.states[0], f.states[0], f.states[1], f.states[2]} {
		id := uuid.NewString()
		f.cities = append(f.cities, id)
		f.organization(id, organization.GeographyInput{ID: id, ParentID: state, Kind: "CITY", Code: fmt.Sprintf("SYNTHETIC_CITY_%d", i), Name: fmt.Sprintf("Synthetic city %d", i), PostalCodes: []string{fmt.Sprintf("60000%d", i)}})
	}
	district, other := uuid.NewString(), uuid.NewString()
	for i, id := range []string{district, other} {
		f.area(classifiedgeo.CreateArea, id, classifiedgeo.AreaInput{ID: id, ParentID: f.states[0], Kind: "DISTRICT", Code: fmt.Sprintf("SYNTHETIC_DISTRICT_%d", i), Name: fmt.Sprintf("Synthetic district %d", i)})
	}
	for i, city := range f.cities[:3] {
		d := district
		if i == 2 {
			d = other
		}
		f.area(classifiedgeo.AssignDistrict, city, classifiedgeo.DistrictInput{CityID: city, DistrictID: d})
	}
	f.exec(`INSERT INTO local_verticals.policies(tenant_id,country,version,currency,estimator_version,review_terms,classified_lifetime_seconds,feature_lifetime_seconds,report_review_threshold,updated_at) VALUES($1,'IN','synthetic-classified-business-v1','INR','unavailable',ARRAY['manual-review'],2592000,604800,2,$2)`, tenant, f.now)
	f.s, err = NewPostgresService(f.runtime, clock, []byte("local-contact-encryption-key-001"))
	if err != nil {
		t.Fatal(err)
	}
	f.s.EnableClassifiedGeography()
	f.s.EnableClassifiedVendorDiscovery()
	f.s.SetMediaValidator(domainTestMediaAuthority{})
	if err = f.s.ClassifiedGeographyReady(ctx); err != nil {
		t.Fatal(err)
	}
	for _, local := range []struct {
		tier   string
		radius float64
	}{{"LOCAL_BASIC", 2000}, {"LOCAL_STANDARD", 5000}, {"LOCAL_PREMIUM", 10000}} {
		micro := local.radius / 6371008.8 * 180 / math.Pi * 1000000
		f.addresses[local.tier+"_IN"] = f.address(0, commercialgeo.Coordinates{Longitude: int64(math.Floor(micro))})
		f.addresses[local.tier+"_OUT"] = f.address(0, commercialgeo.Coordinates{Longitude: int64(math.Ceil(micro))})
	}
	for i := 1; i < 5; i++ {
		f.addresses[fmt.Sprintf("CITY%d", i)] = f.address(i, commercialgeo.Coordinates{Longitude: int64(i) * 300000})
	}
	f.reach("LOCAL_BASIC", nil, time.Now().Add(time.Hour))
	f.ad = f.create(f.vendor, "Business fixture listing", []string{uuid.NewString()})
	return f
}
func (f *classifiedBusinessFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.root.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}
func (f *classifiedBusinessFixture) organization(id string, input organization.GeographyInput) {
	f.t.Helper()
	raw, _ := json.Marshal(input)
	if err := f.org.Apply(f.ctx, organization.Authorization{TenantID: f.buyer.TenantID, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independently governed synthetic discovery geography", GlobalAuthority: true}, organization.CreateGeography, id, raw); err != nil {
		f.t.Fatal(err)
	}
}
func (f *classifiedBusinessFixture) area(action, id string, input any) {
	f.t.Helper()
	raw, _ := json.Marshal(input)
	if err := f.registry.Apply(f.ctx, classifiedgeo.Authorization{TenantID: f.buyer.TenantID, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independently governed synthetic discovery districts"}, action, id, raw); err != nil {
		f.t.Fatal(err)
	}
}
func (f *classifiedBusinessFixture) apply(action, id string, input any) {
	f.t.Helper()
	raw, _ := json.Marshal(input)
	if err := f.geo.Apply(f.ctx, commercialgeo.Authorization{TenantID: f.buyer.TenantID, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent synthetic authority for discovery tests"}, action, id, raw); err != nil {
		f.t.Fatal(action, err)
	}
}
func (f *classifiedBusinessFixture) address(city int, coordinates commercialgeo.Coordinates) string {
	f.t.Helper()
	id := uuid.NewString()
	f.exec(`INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,line1,line2,postal_code,locality,active,serviceable,revision,latitude,longitude,created_at,updated_at) VALUES($1,$2,'IN',$3,'Synthetic home','Private synthetic street','Private synthetic unit',$4,'Synthetic locality',true,true,1,89,179,$5,$5)`, id, f.buyer.TenantID, f.buyer.Subject, fmt.Sprintf("60000%d", city), f.now)
	f.apply(commercialgeo.AttestDeliveryLocation, id, commercialgeo.DeliveryLocationInput{CustomerID: f.buyer.Subject, AddressRevision: 1, CityID: f.cities[city], Coordinates: coordinates, EvidenceReference: "synthetic:test-only-governed-geocoding", ValidUntil: time.Now().Add(2 * time.Hour).UTC().Truncate(time.Microsecond)})
	return id
}
func (f *classifiedBusinessFixture) reach(tier string, states []string, until time.Time) {
	f.t.Helper()
	var application int64
	if err := f.root.QueryRow(f.ctx, `SELECT revision FROM supply.vendor_applications WHERE tenant_id=$1 AND country='IN' AND vendor_identity_id=$2`, f.vendor.TenantID, f.vendor.Subject).Scan(&application); err != nil {
		f.t.Fatal(err)
	}
	f.apply(commercialgeo.SetVendorReach, f.vendor.Subject, commercialgeo.VendorReachInput{ExpectedRevision: f.reachRevision, ApplicationRevision: application, Tier: tier, CityID: f.cities[0], Coordinates: commercialgeo.Coordinates{}, StateIDs: states, EvidenceReference: "synthetic:test-only-governed-business-origin", ValidUntil: until.UTC().Truncate(time.Microsecond)})
	f.reachRevision++
}
func (f *classifiedBusinessFixture) create(owner Actor, title string, assets []string) ClassifiedListing {
	f.t.Helper()
	v, _, err := f.s.CreateClassified(owner, "synthetic-create-"+uuid.NewString(), ClassifiedRequest{Category: "FURNITURE", Title: title, Description: "Synthetic isolated database listing for discovery authority tests.", Price: Money{AmountMinor: 120000, Currency: "INR"}, Locality: "Synthetic locality", Contact: "+919876543210", CityID: f.cities[0], MediaAssetIDs: assets, WhatsAppEnabled: true})
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}
func (f *classifiedBusinessFixture) search(actor Actor, address, query string) (ClassifiedPage, error) {
	return f.s.BrowseClassifieds(actor, ClassifiedSearch{Category: "FURNITURE", Query: query, ViewerAddressID: address})
}
func (f *classifiedBusinessFixture) request(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("X-Planext4u-Tenant", f.buyer.TenantID)
	r.Header.Set("X-Planext4u-Country", f.buyer.Country)
	r.Header.Set("X-Planext4u-Subject", f.buyer.Subject)
	r.Header.Set("X-Planext4u-Roles", "CUSTOMER")
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func TestPostgresClassifiedBusinessEightTiersRegisteredBoundariesAndPrivateViewerLocation(t *testing.T) {
	f := newClassifiedBusinessFixture(t)
	personal := f.create(f.personal, "Personal fixture listing", nil)
	for _, test := range []struct {
		tier, inside, outside string
		states                []string
	}{
		{"LOCAL_BASIC", "LOCAL_BASIC_IN", "LOCAL_BASIC_OUT", nil}, {"LOCAL_STANDARD", "LOCAL_STANDARD_IN", "LOCAL_STANDARD_OUT", nil}, {"LOCAL_PREMIUM", "LOCAL_PREMIUM_IN", "LOCAL_PREMIUM_OUT", nil},
		{"PAN_INDIA_BRONZE", "CITY1", "CITY2", nil}, {"PAN_INDIA_SILVER", "CITY2", "CITY3", nil}, {"PAN_INDIA_GOLD", "CITY3", "CITY4", nil}, {"PAN_INDIA_PLATINUM", "CITY4", "CITY3", []string{f.states[0], f.states[2]}}, {"PAN_INDIA_DIAMOND", "CITY4", "", nil},
	} {
		t.Run(test.tier, func(t *testing.T) {
			f.reach(test.tier, test.states, time.Now().Add(time.Hour))
			inside := f.addresses[test.inside]
			page, err := f.search(f.buyer, inside, "Business fixture")
			if err != nil || len(page.Items) != 1 || page.Items[0].VendorTier != test.tier || page.Items[0].PublisherKind != "VENDOR" {
				t.Fatal("current tier discovery", len(page.Items), err)
			}
			if _, err = f.s.ClassifiedAt(f.buyer, f.ad.ID, inside); err != nil {
				t.Fatal("eligible direct detail", err)
			}
			contact, err := f.s.RevealContactAt(f.buyer, f.ad.ID, ContactRequest{Channel: "PHONE", Consent: true}, inside)
			if err != nil || contact.ContactRevealed != "+919876543210" {
				t.Fatal("eligible explicit contact", err)
			}
			if test.outside != "" {
				outside := f.addresses[test.outside]
				page, err = f.search(f.buyer, outside, "Business fixture")
				if err != nil || len(page.Items) != 0 {
					t.Fatal("tier allowed an outside viewer", len(page.Items), err)
				}
				if _, err = f.s.ClassifiedAt(f.buyer, f.ad.ID, outside); !errors.Is(err, ErrNotFound) {
					t.Fatal("known ID bypassed reach", err)
				}
				if _, err = f.s.RevealContactAt(f.buyer, f.ad.ID, ContactRequest{Channel: "PHONE", Consent: true}, outside); !errors.Is(err, ErrNotFound) {
					t.Fatal("contact bypassed reach", err)
				}
				if _, err = f.s.ResolveClassifiedMediaAt(f.buyer, f.ad.ID, f.ad.MediaAssetIDs[0], outside); !errors.Is(err, ErrNotFound) {
					t.Fatal("media bypassed reach", err)
				}
			}
		})
	}
	t.Run("personal-listings-need-no-viewer-address-and-registered-origin-remains-exact", func(t *testing.T) {
		page, err := f.search(f.buyer, "", "Personal fixture")
		if err != nil || len(page.Items) != 1 || page.Items[0].ID != personal.ID || page.Items[0].PublisherKind != "USER" {
			t.Fatal("personal listing incorrectly required a commercial address", page, err)
		}
		page, err = f.search(f.buyer, "", "Business fixture")
		if err != nil || len(page.Items) != 0 {
			t.Fatal("missing viewer address widened business reach", page, err)
		}
		if _, err = f.s.Classified(f.buyer, f.ad.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal("legacy detail path bypassed audience", err)
		}
		page, err = f.s.BrowseClassifieds(f.buyer, ClassifiedSearch{Query: "Business fixture", GeographyKind: "CITY", GeographyID: f.cities[4], ViewerAddressID: f.addresses["CITY4"]})
		if err != nil || len(page.Items) != 0 {
			t.Fatal("national tier widened the listing's selected registration boundary", page, err)
		}
		foreign := f.buyer
		foreign.Country = "NG"
		if _, err = f.search(foreign, f.addresses["CITY4"], "Business fixture"); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("country scope accepted an IN address", err)
		}
		other := f.personal
		if _, err = f.search(other, f.addresses["CITY4"], "Business fixture"); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("another customer used the viewer address", err)
		}
	})
	t.Run("real-http-viewer-projection-and-detail-do-not-leak-address-or-coordinate-proof", func(t *testing.T) {
		h, _ := NewHandler(f.s)
		for _, path := range []string{"/v1/classifieds/viewer-locations?limit=50", "/v1/classifieds/listings?viewer_address_id=" + f.addresses["CITY4"], "/v1/classifieds/listings/" + f.ad.ID + "?viewer_address_id=" + f.addresses["CITY4"]} {
			r := httptest.NewRecorder()
			h.ServeHTTP(r, f.request("GET", path, ""))
			if r.Code != 200 {
				t.Fatal(path, r.Code, r.Body.String())
			}
			body := r.Body.String()
			for _, private := range []string{"Private synthetic street", "Private synthetic unit", "latitude", "longitude", "coordinates", "authority_fingerprint", "application_revision", "evidence_reference"} {
				if strings.Contains(body, private) {
					t.Fatal("private source appeared in public projection", private)
				}
			}
		}
	})
}

type classifiedBusinessMediaProbe struct {
	f     *classifiedBusinessFixture
	calls int
	hook  func(context.Context) error
}

func (p *classifiedBusinessMediaProbe) ResolvePrivateRead(ctx context.Context, claims media.PrivateReadClaims) (media.PrivatePresentation, error) {
	p.calls++
	// A real query through the same MaxConns1 owner pool proves the source
	// transaction was released before independent media I/O.
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var one int
	if err := p.f.runtime.QueryRow(bounded, `SELECT 1`).Scan(&one); err != nil {
		return media.PrivatePresentation{}, err
	}
	if p.hook != nil {
		if err := p.hook(ctx); err != nil {
			return media.PrivatePresentation{}, err
		}
	}
	if claims.OwnerID != p.f.vendor.Subject || claims.RequesterID != p.f.buyer.Subject || claims.TenantID != p.f.buyer.TenantID || claims.Country != "IN" || claims.Purpose != media.PurposeClassifiedImage {
		return media.PrivatePresentation{}, errors.New("incorrect scoped media claims")
	}
	return media.PrivatePresentation{AssetID: claims.AssetID, URL: "https://synthetic.invalid/private-classified-test-only", ContentType: "image/jpeg", Width: 10, Height: 10, ExpiresAt: time.Unix(claims.ExpiresAt, 0)}, nil
}

type classifiedBusinessMediaValidator struct{ hook func(context.Context) error }

func (v classifiedBusinessMediaValidator) Validate(ctx context.Context, tenant, country, owner, asset string, purpose media.Purpose, _ ...string) error {
	if v.hook != nil {
		return v.hook(ctx)
	}
	return nil
}

func TestPostgresClassifiedBusinessCurrentAuthorityMediaRacesAndGrantOutage(t *testing.T) {
	f := newClassifiedBusinessFixture(t)
	inside := f.addresses["LOCAL_BASIC_IN"]
	probe := &classifiedBusinessMediaProbe{f: f}
	f.s.SetPrivateReadResolver(probe)
	deny := func() {
		t.Helper()
		page, err := f.search(f.buyer, inside, "Business fixture")
		if err != nil || len(page.Items) != 0 {
			t.Fatal("ineligible vendor remained visible", page, err)
		}
		if _, err = f.s.ClassifiedAt(f.buyer, f.ad.ID, inside); !errors.Is(err, ErrNotFound) {
			t.Fatal("ineligible detail", err)
		}
		if _, err = f.s.RevealContactAt(f.buyer, f.ad.ID, ContactRequest{Channel: "PHONE", Consent: true}, inside); !errors.Is(err, ErrNotFound) {
			t.Fatal("ineligible contact", err)
		}
		before := probe.calls
		if _, err = f.s.ResolveClassifiedMediaAt(f.buyer, f.ad.ID, f.ad.MediaAssetIDs[0], inside); !errors.Is(err, ErrNotFound) || probe.calls != before {
			t.Fatal("ineligible media invoked the resolver", err, probe.calls, before)
		}
	}
	allow := func() {
		t.Helper()
		page, err := f.search(f.buyer, inside, "Business fixture")
		if err != nil || len(page.Items) != 1 {
			t.Fatal("current vendor not visible", page, err)
		}
	}
	t.Run("actual-reach-proof-and-owner-pool-released-before-media", func(t *testing.T) {
		p, err := f.s.ResolveClassifiedMediaAt(f.buyer, f.ad.ID, f.ad.MediaAssetIDs[0], inside)
		if err != nil || p.AssetID != f.ad.MediaAssetIDs[0] || probe.calls != 1 {
			t.Fatal("eligible media boundary", err, probe.calls)
		}
	})
	t.Run("known-id-report-cannot-return-content-or-write-without-reach", func(t *testing.T) {
		request := ReportRequest{Reason: "SCAM", Details: "Synthetic source-bound report test"}
		for _, address := range []string{"", f.addresses["LOCAL_BASIC_OUT"]} {
			if _, _, err := f.s.ReportClassifiedAt(f.buyer, "outside-report-"+uuid.NewString(), f.ad.ID, request, address); !errors.Is(err, ErrNotFound) {
				t.Fatal("report endpoint bypassed known-ID audience", err)
			}
		}
		var count int
		if err := f.root.QueryRow(f.ctx, `SELECT count(*) FROM local_verticals.reports WHERE listing_id=$1`, f.ad.ID).Scan(&count); err != nil || count != 0 {
			t.Fatal("denied report changed the source", count, err)
		}
		key := "inside-report-" + uuid.NewString()
		value, replay, err := f.s.ReportClassifiedAt(f.buyer, key, f.ad.ID, request, inside)
		if err != nil || replay || value.ReportCount != 1 {
			t.Fatal("eligible report", value, err)
		}
		if _, replay, err = f.s.ReportClassifiedAt(f.buyer, key, f.ad.ID, request, inside); err != nil || !replay {
			t.Fatal("eligible report replay", err, replay)
		}
		f.exec(`UPDATE identity.participant_profiles SET status='REGISTERED',revision=revision+1 WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, f.vendor.TenantID, f.vendor.Subject)
		if _, _, err = f.s.ReportClassifiedAt(f.buyer, key, f.ad.ID, request, inside); !errors.Is(err, ErrNotFound) {
			t.Fatal("saved report receipt exposed revoked content", err)
		}
		f.exec(`UPDATE identity.participant_profiles SET status='ONLINE',revision=revision+1 WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, f.vendor.TenantID, f.vendor.Subject)
		if err = f.root.QueryRow(f.ctx, `SELECT count(*) FROM local_verticals.reports WHERE listing_id=$1`, f.ad.ID).Scan(&count); err != nil || count != 1 {
			t.Fatal("report replay duplicated mutation", count, err)
		}
	})
	t.Run("disabled-business-capability-denies-known-ids-without-future-read-grants", func(t *testing.T) {
		personal := f.create(f.personal, "Personal fallback fixture", nil)
		f.s.classifiedVendorDiscovery.Store(false)
		f.exec(`REVOKE SELECT ON identity.classified_business_authority FROM planext4u_local_verticals_runtime`)
		f.exec(`REVOKE EXECUTE ON FUNCTION identity.classified_subject_is_active(text,text,text) FROM planext4u_local_verticals_runtime`)
		defer func() {
			f.exec(`GRANT SELECT ON identity.classified_business_authority TO planext4u_local_verticals_runtime`)
			f.exec(`GRANT EXECUTE ON FUNCTION identity.classified_subject_is_active(text,text,text) TO planext4u_local_verticals_runtime`)
			f.s.EnableClassifiedVendorDiscovery()
		}()
		if err := f.s.ClassifiedGeographyReady(f.ctx); err != nil {
			t.Fatal("private geography unexpectedly needed the unavailable future business grants", err)
		}
		if _, err := f.s.Classified(f.buyer, f.ad.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal("disabled capability reopened known-ID business detail", err)
		}
		if _, err := f.s.RevealContact(f.buyer, f.ad.ID, ContactRequest{Channel: "PHONE", Consent: true}); !errors.Is(err, ErrNotFound) {
			t.Fatal("disabled capability reopened business contact", err)
		}
		before := probe.calls
		if _, err := f.s.ResolveClassifiedMedia(f.buyer, f.ad.ID, f.ad.MediaAssetIDs[0]); !errors.Is(err, ErrNotFound) || probe.calls != before {
			t.Fatal("disabled capability reopened business media", err)
		}
		if _, _, err := f.s.ReportClassified(f.buyer, "disabled-report-"+uuid.NewString(), f.ad.ID, ReportRequest{Reason: "SCAM"}); !errors.Is(err, ErrNotFound) {
			t.Fatal("disabled capability reopened report detail", err)
		}
		if _, err := f.s.Classified(f.vendor, f.ad.ID); err != nil {
			t.Fatal("owner lost management access during a capability outage", err)
		}
		if _, err := f.s.Classified(f.buyer, personal.ID); err != nil {
			t.Fatal("personal listing was blocked with the business capability off", err)
		}
	})
	t.Run("current-online-application-role-deletion-and-head-evidence", func(t *testing.T) {
		f.exec(`UPDATE identity.participant_profiles SET status='REGISTERED',revision=revision+1 WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, f.vendor.TenantID, f.vendor.Subject)
		deny()
		if _, err := f.s.ClassifiedAt(f.vendor, f.ad.ID, ""); err != nil {
			t.Fatal("offline owner lost management access", err)
		}
		if _, _, err := f.s.CreateClassified(f.vendor, "offline-no-publish", ClassifiedRequest{Category: "FURNITURE", Title: "Blocked business listing", Description: "This isolated fixture must not become a published listing.", Price: Money{Currency: "INR"}, Locality: "Synthetic locality", Contact: "+919876543210", CityID: f.cities[0]}); err == nil {
			t.Fatal("offline business published")
		}
		f.exec(`UPDATE identity.participant_profiles SET status='ONLINE',revision=revision+1 WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, f.vendor.TenantID, f.vendor.Subject)
		allow()
		f.exec(`UPDATE supply.vendor_applications SET revision=revision+1 WHERE tenant_id=$1 AND country='IN' AND vendor_identity_id=$2`, f.vendor.TenantID, f.vendor.Subject)
		deny()
		f.reach("LOCAL_BASIC", nil, time.Now().Add(time.Hour))
		allow()
		f.exec(`DELETE FROM identity.identity_roles WHERE identity_id=$1 AND role='VENDOR'`, f.vendor.Subject)
		deny()
		f.exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'VENDOR',$2)`, f.vendor.Subject, f.now)
		allow()
		deletionID := uuid.NewString()
		f.exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,reason,requested_at,effective_at) VALUES($1,$2,'SCHEDULED','Synthetic source privacy revocation',$3,$4)`, deletionID, f.vendor.Subject, f.now.Add(-31*24*time.Hour), f.now.Add(-24*time.Hour))
		deny()
		f.exec(`DELETE FROM identity.account_deletion_requests WHERE id=$1`, deletionID)
		allow()
		var original []byte
		if err := f.root.QueryRow(f.ctx, `SELECT snapshot FROM configuration.vendor_geographic_reach WHERE tenant_id=$1 AND country='IN' AND vendor_id=$2`, f.vendor.TenantID, f.vendor.Subject).Scan(&original); err != nil {
			t.Fatal(err)
		}
		for _, malformed := range []string{`jsonb_set(snapshot,'{application_revision}','"malformed"'::jsonb)`, `jsonb_set(snapshot,'{coordinates,latitude_microdegrees}','"not-a-coordinate"'::jsonb)`, `jsonb_set(snapshot,'{active}','false'::jsonb)`} {
			f.exec(`UPDATE configuration.vendor_geographic_reach SET snapshot=`+malformed+` WHERE tenant_id=$1 AND country='IN' AND vendor_id=$2`, f.vendor.TenantID, f.vendor.Subject)
			deny()
			f.exec(`UPDATE configuration.vendor_geographic_reach SET snapshot=$3 WHERE tenant_id=$1 AND country='IN' AND vendor_id=$2`, f.vendor.TenantID, f.vendor.Subject, original)
		}
		allow()
	})
	t.Run("revocation-during-reference-check-prevents-resolver-call", func(t *testing.T) {
		before := probe.calls
		f.s.SetMediaValidator(classifiedBusinessMediaValidator{hook: func(ctx context.Context) error {
			_, err := f.root.Exec(ctx, `UPDATE identity.participant_profiles SET status='REGISTERED',revision=revision+1 WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, f.vendor.TenantID, f.vendor.Subject)
			return err
		}})
		if _, err := f.s.ResolveClassifiedMediaAt(f.buyer, f.ad.ID, f.ad.MediaAssetIDs[0], inside); !errors.Is(err, ErrNotFound) || probe.calls != before {
			t.Fatal("post-validation revocation did not prevent media presentation", err, probe.calls, before)
		}
		f.exec(`UPDATE identity.participant_profiles SET status='ONLINE',revision=revision+1 WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, f.vendor.TenantID, f.vendor.Subject)
		f.s.SetMediaValidator(domainTestMediaAuthority{})
	})
	t.Run("revocation-during-resolver-discards-its-late-result", func(t *testing.T) {
		probe.hook = func(ctx context.Context) error {
			raw, _ := json.Marshal(commercialgeo.RevokeInput{ExpectedRevision: f.reachRevision})
			return f.geo.Apply(ctx, commercialgeo.Authorization{TenantID: f.vendor.TenantID, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent synthetic revocation during provider read"}, commercialgeo.RevokeVendorReach, f.vendor.Subject, raw)
		}
		if _, err := f.s.ResolveClassifiedMediaAt(f.buyer, f.ad.ID, f.ad.MediaAssetIDs[0], inside); !errors.Is(err, ErrNotFound) {
			t.Fatal("revoked provider result reached the viewer", err)
		}
		probe.hook = nil
		f.reachRevision++
		f.reach("LOCAL_BASIC", nil, time.Now().Add(time.Hour))
		allow()
	})
	t.Run("actual-source-read-outage-is-not-an-empty-success", func(t *testing.T) {
		f.exec(`REVOKE SELECT ON identity.classified_business_authority FROM planext4u_local_verticals_runtime`)
		defer f.exec(`GRANT SELECT ON identity.classified_business_authority TO planext4u_local_verticals_runtime`)
		if err := f.s.ClassifiedGeographyReady(f.ctx); err == nil {
			t.Fatal("read outage left business discovery ready")
		}
		if _, err := f.search(f.buyer, inside, "Business fixture"); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatal("dependency outage returned empty business inventory", err)
		}
		if _, err := f.s.ClassifiedAt(f.buyer, f.ad.ID, inside); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatal("detail hid a source grant outage as an ineligible vendor", err)
		}
	})
	t.Run("restricted-reader-cannot-author-source-or-private-facts", func(t *testing.T) {
		for _, sql := range []string{`UPDATE configuration.vendor_geographic_reach SET active=false`, `UPDATE commerce.customer_addresses SET line1='forged'`, `UPDATE supply.vendor_applications SET verified=true`, `SELECT device_id FROM identity.sessions`, `SELECT attributes FROM identity.participant_profiles`} {
			if _, err := f.runtime.Exec(f.ctx, sql); err == nil {
				t.Fatal("classified runtime obtained unrelated private/source authority", sql)
			}
		}
	})
	t.Run("legacy-approved-application-with-no-online-enrollment-cannot-publish", func(t *testing.T) {
		legacy := f.vendor
		legacy.Subject = uuid.NewString()
		f.exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'synthetic-classified-business',$1,$3)`, legacy.Subject, legacy.TenantID, f.now)
		f.exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'CUSTOMER',$2),($1,'VENDOR',$2)`, legacy.Subject, f.now)
		f.exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Synthetic legacy source','PRODUCT','Synthetic contact',true,$4,$4)`, uuid.NewString(), legacy.TenantID, legacy.Subject, f.now)
		f.apply(commercialgeo.SetVendorReach, legacy.Subject, commercialgeo.VendorReachInput{ApplicationRevision: 1, Tier: "PAN_INDIA_DIAMOND", CityID: f.cities[0], Coordinates: commercialgeo.Coordinates{}, EvidenceReference: "synthetic:legacy-source-not-online-enrollment", ValidUntil: time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)})
		if _, _, err := f.s.CreateClassified(legacy, "legacy-business-no-publish", ClassifiedRequest{Category: "FURNITURE", Title: "Unenrolled business listing", Description: "This source is intentionally missing current online enrollment.", Price: Money{Currency: "INR"}, Locality: "Synthetic locality", Contact: "+919876543210", CityID: f.cities[0]}); !errors.Is(err, ErrGeographyUnavailable) {
			t.Fatal("missing ONLINE enrollment was treated as current business eligibility", err)
		}
		var count int
		if err := f.root.QueryRow(f.ctx, `SELECT count(*) FROM local_verticals.classified_listings WHERE owner_identity_id=$1`, legacy.Subject).Scan(&count); err != nil || count != 0 {
			t.Fatal("ineligible publication had a durable effect", count, err)
		}
	})
	t.Run("database-clock-expiry-after-source-lock-wait", func(t *testing.T) {
		var until time.Time
		if err := f.root.QueryRow(f.ctx, `SELECT GREATEST(clock_timestamp(),$1::timestamptz)+interval '800 milliseconds'`, f.now).Scan(&until); err != nil {
			t.Fatal(err)
		}
		f.reach("LOCAL_BASIC", nil, until)
		blocker, err := f.root.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer blocker.Rollback(f.ctx)
		var pid int
		if err = blocker.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if _, err = blocker.Exec(f.ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "commercialgeo:"+f.vendor.TenantID); err != nil {
			t.Fatal(err)
		}
		type outcome struct {
			page ClassifiedPage
			err  error
		}
		done := make(chan outcome, 1)
		go func() { page, err := f.search(f.buyer, inside, "Business fixture"); done <- outcome{page, err} }()
		deadline := time.Now().Add(2 * time.Second)
		for {
			var blocked bool
			if err = f.root.QueryRow(f.ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("no actual source lock wait observed")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if _, err = blocker.Exec(f.ctx, `SELECT pg_sleep(GREATEST(0,EXTRACT(EPOCH FROM ($1::timestamptz-clock_timestamp())))+0.025)`, until); err != nil {
			t.Fatal(err)
		}
		var observed time.Time
		if err = blocker.QueryRow(f.ctx, `SELECT clock_timestamp()`).Scan(&observed); err != nil || observed.Before(until) {
			t.Fatal("database deadline was not crossed before releasing source lock", observed, until, err)
		}
		if err = blocker.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		result := <-done
		if result.err != nil || len(result.page.Items) != 0 {
			t.Fatal("expired source survived a real lock wait under the old configured clock", result.page, result.err)
		}
		deny()
	})
}

func TestPostgresClassifiedBusinessOpaquePaginationCurrentAddressAndBoundedCandidates(t *testing.T) {
	f := newClassifiedBusinessFixture(t)
	f.reach("PAN_INDIA_DIAMOND", nil, time.Now().Add(time.Hour))
	for i := 0; i < 3; i++ {
		f.create(f.vendor, fmt.Sprintf("Business page fixture %d", i), nil)
	}
	address := f.addresses["LOCAL_BASIC_IN"]
	filter := ClassifiedSearch{Query: "Business page fixture", Category: "FURNITURE", ViewerAddressID: address, Limit: 1}
	first, err := f.s.BrowseClassifieds(f.buyer, filter)
	if err != nil || len(first.Items) != 1 || !strings.HasPrefix(first.NextCursor, "cd1_") {
		t.Fatal("first scoped business page", first, err)
	}
	filter.Cursor = first.NextCursor
	second, err := f.s.BrowseClassifieds(f.buyer, filter)
	if err != nil || len(second.Items) != 1 || second.Items[0].ID == first.Items[0].ID {
		t.Fatal("cursor duplicated or lost a business page", second, err)
	}
	changed := filter
	changed.Query = "other query"
	if _, err = f.s.BrowseClassifieds(f.buyer, changed); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("cursor crossed its filter", err)
	}
	changed = filter
	changed.ViewerAddressID = f.addresses["CITY4"]
	if _, err = f.s.BrowseClassifieds(f.buyer, changed); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("cursor crossed selected viewer locations", err)
	}
	locations, err := f.s.ClassifiedViewerLocations(f.ctx, f.buyer, "", 1)
	if err != nil || len(locations.Items) != 1 || !strings.HasPrefix(locations.NextCursor, "cd1_") {
		t.Fatal("viewer location page", locations, err)
	}
	more, err := f.s.ClassifiedViewerLocations(f.ctx, f.buyer, locations.NextCursor, 1)
	if err != nil || len(more.Items) != 1 || more.Items[0].AddressID == locations.Items[0].AddressID {
		t.Fatal("viewer location cursor did not advance", more, err)
	}
	if _, err = f.s.ClassifiedViewerLocations(f.ctx, f.personal, locations.NextCursor, 1); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("viewer location cursor crossed accounts", err)
	}
	var original commercialgeo.DeliveryLocation
	var raw []byte
	if err = f.root.QueryRow(f.ctx, `SELECT snapshot FROM configuration.delivery_geographic_locations WHERE tenant_id=$1 AND country='IN' AND address_id=$2`, f.buyer.TenantID, address).Scan(&raw); err != nil || json.Unmarshal(raw, &original) != nil {
		t.Fatal("original address evidence", err)
	}
	f.exec(`UPDATE commerce.customer_addresses SET revision=revision+1,line2='Updated private synthetic unit' WHERE id=$1`, address)
	f.apply(commercialgeo.AttestDeliveryLocation, address, commercialgeo.DeliveryLocationInput{ExpectedRevision: original.Revision, CustomerID: f.buyer.Subject, AddressRevision: original.AddressRevision + 1, CityID: original.CityID, Coordinates: original.Coordinates, EvidenceReference: "synthetic:independently-reverified-address", ValidUntil: time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)})
	if _, err = f.s.BrowseClassifieds(f.buyer, filter); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("old cursor retained prior address authority after reattestation", err)
	}
	filter.Cursor = ""
	if page, err := f.s.BrowseClassifieds(f.buyer, filter); err != nil || len(page.Items) != 1 {
		t.Fatal("new query could not use the current address", page, err)
	}
	// Adversarial historical index entries share one now-invalid source. They
	// must not cause unbounded scan work or expose skipped private listing IDs.
	f.exec(`INSERT INTO local_verticals.classified_listings(id,tenant_id,country,owner_identity_id,revision,category,title,description,price_amount_minor,currency,locality,status,plan,encrypted_contact,contact_last4,expires_at,created_at,updated_at,registered_city_id,publisher_kind)
 SELECT gen_random_uuid(),tenant_id,country,owner_identity_id,1,category,'Bounded candidate fixture',description,price_amount_minor,currency,locality,status,'STANDARD',encrypted_contact,contact_last4,expires_at,created_at,updated_at,registered_city_id,'VENDOR'
 FROM local_verticals.classified_listings CROSS JOIN generate_series(1,1001) WHERE id=$1`, f.ad.ID)
	var vendorRaw []byte
	if err = f.root.QueryRow(f.ctx, `SELECT snapshot FROM configuration.vendor_geographic_reach WHERE tenant_id=$1 AND country='IN' AND vendor_id=$2`, f.vendor.TenantID, f.vendor.Subject).Scan(&vendorRaw); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE configuration.vendor_geographic_reach SET snapshot=jsonb_set(snapshot,'{active}','false'::jsonb) WHERE tenant_id=$1 AND country='IN' AND vendor_id=$2`, f.vendor.TenantID, f.vendor.Subject)
	defer f.exec(`UPDATE configuration.vendor_geographic_reach SET snapshot=$3 WHERE tenant_id=$1 AND country='IN' AND vendor_id=$2`, f.vendor.TenantID, f.vendor.Subject, vendorRaw)
	bounded := ClassifiedSearch{Query: "Bounded candidate fixture", Category: "FURNITURE", ViewerAddressID: address, Limit: 1}
	page, err := f.s.BrowseClassifieds(f.buyer, bounded)
	if err != nil || len(page.Items) != 0 || !strings.HasPrefix(page.NextCursor, "cd1_") {
		t.Fatal("candidate cap did not produce an opaque continuation", page, err)
	}
	bounded.Cursor = page.NextCursor
	page, err = f.s.BrowseClassifieds(f.buyer, bounded)
	if err != nil || len(page.Items) != 0 || page.NextCursor != "" {
		t.Fatal("bounded continuation skipped or repeated candidates", page, err)
	}
}
