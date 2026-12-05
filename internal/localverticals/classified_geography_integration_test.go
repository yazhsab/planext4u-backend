//go:build integration

package localverticals

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/organization"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPostgresClassifiedRegisteredBoundariesJobsMatrimonyAndPrivateLifecycle(t *testing.T) {
	raw := os.Getenv("CLASSIFIED_LISTING_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("CLASSIFIED_LISTING_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	err = runner.Up(ctx, all, "all")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	restricted := func(role string) *pgxpool.Pool {
		t.Helper()
		cfg, _ := pgxpool.ParseConfig(raw)
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, err := c.Exec(ctx, "SET ROLE "+role); return err }
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	admin, runtime := restricted("planext4u_admin_runtime"), restricted("planext4u_local_verticals_runtime")
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	owner := Actor{TenantID: uuid.NewString(), Country: "IN", Subject: uuid.NewString(), Roles: []string{"CUSTOMER"}}
	buyer := owner
	buyer.Subject = uuid.NewString()
	for _, subject := range []string{owner.Subject, buyer.Subject} {
		if _, err = pool.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, subject, owner.TenantID, now); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'CUSTOMER',$2)`, subject, now); err != nil {
			t.Fatal(err)
		}
	}
	org, _ := organization.NewService(admin, clock)
	registry, _ := classifiedgeo.NewService(admin, clock)
	orgApply := func(action, target string, value any) {
		t.Helper()
		payload, _ := json.Marshal(value)
		if err := org.Apply(ctx, organization.Authorization{TenantID: owner.TenantID, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Canonical marketplace geography fixture", GlobalAuthority: true}, action, target, payload); err != nil {
			t.Fatal(action, err)
		}
	}
	geoApply := func(action, target string, value any) {
		t.Helper()
		payload, _ := json.Marshal(value)
		if err := registry.Apply(ctx, classifiedgeo.Authorization{TenantID: owner.TenantID, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Explicit marketplace area authority"}, action, target, payload); err != nil {
			t.Fatal(action, err)
		}
	}
	hq, nation, state, otherState := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	orgApply(organization.CreateGeography, hq, organization.GeographyInput{ID: hq, Kind: "HQ", Name: "Global headquarters"})
	orgApply(organization.CreateGeography, nation, organization.GeographyInput{ID: nation, Kind: "COUNTRY", ParentID: hq, Code: "IN", Name: "India"})
	for _, v := range []organization.GeographyInput{{ID: state, ParentID: nation, Kind: "STATE", Code: "TN", Name: "Tamil Nadu", ZoneCode: "SOUTH"}, {ID: otherState, ParentID: nation, Kind: "STATE", Code: "KA", Name: "Karnataka", ZoneCode: "WEST"}} {
		orgApply(organization.CreateGeography, v.ID, v)
	}
	cities := []string{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()}
	for i, city := range cities {
		parent := state
		if i == 3 {
			parent = otherState
		}
		orgApply(organization.CreateGeography, city, organization.GeographyInput{ID: city, ParentID: parent, Kind: "CITY", Code: []string{"COIMBATORE", "POLLACHI", "CHENNAI", "BENGALURU"}[i], Name: []string{"Coimbatore", "Pollachi", "Chennai", "Bengaluru"}[i]})
	}
	district, otherDistrict, area, otherArea := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, v := range []classifiedgeo.AreaInput{{ID: district, Kind: "DISTRICT", ParentID: state, Code: "COIMBATORE_DISTRICT", Name: "Coimbatore District"}, {ID: otherDistrict, Kind: "DISTRICT", ParentID: state, Code: "CHENNAI_DISTRICT", Name: "Chennai District"}, {ID: area, Kind: "NEIGHBORHOOD", ParentID: cities[0], Code: "ONDIPUDUR", Name: "Ondipudur"}, {ID: otherArea, Kind: "NEIGHBORHOOD", ParentID: cities[0], Code: "SINGANALLUR", Name: "Singanallur"}} {
		geoApply(classifiedgeo.CreateArea, v.ID, v)
	}
	for i, city := range cities[:3] {
		d := district
		if i == 2 {
			d = otherDistrict
		}
		geoApply(classifiedgeo.AssignDistrict, city, classifiedgeo.DistrictInput{CityID: city, DistrictID: d})
	}
	if _, err = pool.Exec(ctx, `INSERT INTO local_verticals.policies(tenant_id,country,version,currency,estimator_version,review_terms,classified_lifetime_seconds,feature_lifetime_seconds,report_review_threshold,updated_at) VALUES($1,'IN','market-v1','INR','unavailable',ARRAY['manual-review'],2592000,604800,2,$2)`, owner.TenantID, now); err != nil {
		t.Fatal(err)
	}
	key := []byte("local-contact-encryption-key-001")
	service, _ := NewPostgresService(runtime, clock, key)
	generic := func(city, neighborhood string) ClassifiedRequest {
		return ClassifiedRequest{Category: "FURNITURE", Title: "Quality wooden desk", Description: "A clean desk in good condition for collection.", Price: Money{AmountMinor: 120000, Currency: "INR"}, Locality: "Ondipudur Coimbatore", Contact: "+919876543210", CityID: city, NeighborhoodID: neighborhood}
	}
	legacyRequest := generic("", "")
	legacy, _, err := service.CreateClassified(owner, "legacy-unregistered-ad", legacyRequest)
	if err != nil {
		t.Fatal(err)
	}
	service.EnableClassifiedGeography()
	if err = service.ClassifiedGeographyReady(ctx); err != nil {
		t.Fatal(err)
	}
	create := func(request ClassifiedRequest) ClassifiedListing {
		t.Helper()
		ad, _, err := service.CreateClassified(owner, "classified-"+uuid.NewString(), request)
		if err != nil {
			t.Fatal(err)
		}
		return ad
	}
	ads := []ClassifiedListing{}
	for i, city := range cities {
		neighborhood := ""
		if i == 0 {
			neighborhood = area
		}
		ads = append(ads, create(generic(city, neighborhood)))
	}
	jobRequest := generic(cities[0], otherArea)
	jobRequest.Category = "JOBS"
	jobRequest.Title = "Senior electrical technician"
	jobRequest.Price.AmountMinor = 0
	jobRequest.Job = &ClassifiedJob{Employer: "Local Engineering", EmploymentType: "FULL_TIME", WorkMode: "ONSITE", SalaryMinMinor: 5000000, SalaryMaxMinor: 7000000, SalaryPeriod: "MONTHLY", MinimumExperienceYears: 3, Skills: []string{"Electrical systems", "Safety"}}
	job := create(jobRequest)
	marriageRequest := generic(cities[0], area)
	marriageRequest.Category = "MATRIMONY"
	marriageRequest.Title = "A thoughtful family introduction"
	marriageRequest.Price.AmountMinor = 0
	marriageRequest.Matrimony = &ClassifiedMatrimony{ProfileFor: "SELF", DisplayName: "Ananya", AgeYears: 29, Gender: "FEMALE", Education: "Graduate", Occupation: "Architect", ProfileConsent: true}
	marriage := create(marriageRequest)
	browse := func(filter ClassifiedSearch, count int) ClassifiedPage {
		t.Helper()
		page, err := service.BrowseClassifieds(buyer, filter)
		if err != nil || len(page.Items) != count {
			t.Fatalf("filter=%+v expected=%d got=%+v err=%v", filter, count, page, err)
		}
		return page
	}
	t.Run("six-exact-boundaries-do-not-use-locality-substrings", func(t *testing.T) {
		for _, v := range []struct {
			kind, id string
			count    int
		}{{"NATIONAL", nation, 6}, {"ZONE", "ZONE:SOUTH", 5}, {"STATE", state, 5}, {"DISTRICT", district, 4}, {"CITY", cities[0], 3}, {"NEIGHBORHOOD", area, 2}} {
			page := browse(ClassifiedSearch{GeographyKind: v.kind, GeographyID: v.id}, v.count)
			for _, ad := range page.Items {
				if ad.Location == nil || ad.GeographyStatus != "REGISTERED" || ad.ID == legacy.ID {
					t.Fatal("unregistered listing escaped exact filter", ad)
				}
			}
		}
		first := browse(ClassifiedSearch{GeographyKind: "STATE", GeographyID: state, Limit: 2}, 2)
		if first.NextCursor == "" {
			t.Fatal(first)
		}
		second := browse(ClassifiedSearch{GeographyKind: "STATE", GeographyID: state, Limit: 2, Cursor: first.NextCursor}, 2)
		if second.Items[0].ID == first.Items[0].ID {
			t.Fatal("cursor duplicated result")
		}
		foreign := buyer
		foreign.TenantID = uuid.NewString()
		if _, err := service.BrowseClassifieds(foreign, ClassifiedSearch{GeographyKind: "CITY", GeographyID: cities[0]}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("foreign boundary accepted", err)
		}
	})
	t.Run("dedicated-job-and-adult-consented-matrimony-filters", func(t *testing.T) {
		browse(ClassifiedSearch{Category: "JOBS", EmploymentType: "FULL_TIME", WorkMode: "ONSITE", MinSalaryMinor: 6000000, SalaryPeriod: "MONTHLY"}, 1)
		browse(ClassifiedSearch{Category: "JOBS", WorkMode: "REMOTE"}, 0)
		browse(ClassifiedSearch{Category: "JOBS", MinSalaryMinor: 8000000, SalaryPeriod: "MONTHLY"}, 0)
		browse(ClassifiedSearch{Category: "MATRIMONY", MinimumAge: 25, MaximumAge: 30, Gender: "FEMALE"}, 1)
		browse(ClassifiedSearch{Category: "MATRIMONY", Gender: "MALE"}, 0)
		for _, request := range []ClassifiedRequest{func() ClassifiedRequest { v := jobRequest; v.Job = nil; return v }(), func() ClassifiedRequest {
			v := marriageRequest
			m := *v.Matrimony
			m.AgeYears = 17
			v.Matrimony = &m
			return v
		}(), func() ClassifiedRequest {
			v := marriageRequest
			m := *v.Matrimony
			m.ProfileConsent = false
			v.Matrimony = &m
			return v
		}(), generic(cities[1], area)} {
			if _, _, err := service.CreateClassified(owner, "invalid-"+uuid.NewString(), request); !errors.Is(err, ErrInvalidRequest) {
				t.Fatal("invalid profile/registration accepted", err)
			}
		}
		if _, err := service.BrowseClassifieds(buyer, ClassifiedSearch{Category: "JOBS", MinimumAge: 25}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("incompatible filters accepted", err)
		}
	})
	t.Run("restart-public-privacy-and-consented-contact", func(t *testing.T) {
		restarted, _ := NewPostgresService(runtime, clock, key)
		restarted.EnableClassifiedGeography()
		for _, id := range []string{job.ID, marriage.ID} {
			ad, err := restarted.Classified(buyer, id)
			if err != nil || ad.Location == nil {
				t.Fatal(ad, err)
			}
			raw, _ := json.Marshal(publicClassified(ad))
			if strings.Contains(string(raw), owner.Subject) || strings.Contains(string(raw), "9876543210") || strings.Contains(string(raw), "encrypted_contact") {
				t.Fatal("public profile disclosed private authority", string(raw))
			}
		}
		if _, err := restarted.RevealContact(buyer, job.ID, ContactRequest{Channel: "PHONE"}); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
		disclosed, err := restarted.RevealContact(buyer, job.ID, ContactRequest{Channel: "PHONE", Consent: true})
		if err != nil || disclosed.ContactRevealed != "+919876543210" {
			t.Fatal(disclosed, err)
		}
	})
	t.Run("owner-edit-registers-legacy-and-changes-typed-category-atomically", func(t *testing.T) {
		request := legacyRequest
		request.CityID = cities[0]
		request.NeighborhoodID = area
		registered, _, err := service.EditClassified(owner, "register-legacy-ad", legacy.ID, legacy.Revision, request)
		if err != nil || registered.Location == nil {
			t.Fatal(registered, err)
		}
		switched := generic(cities[0], area)
		changed, _, err := service.EditClassified(owner, "change-job-to-item", job.ID, job.Revision, switched)
		if err != nil || changed.Job != nil || changed.Category != "FURNITURE" {
			t.Fatal("typed profile survived category change", changed, err)
		}
		if _, _, err = service.EditClassified(buyer, "not-owner-edit", changed.ID, changed.Revision, switched); !errors.Is(err, ErrNotFound) {
			t.Fatal("other owner changed listing", err)
		}
		removed, _, err := service.WithdrawClassified(owner, "withdraw-registered-ad", ads[0].ID, ads[0].Revision)
		if err != nil || removed.Status != "WITHDRAWN" {
			t.Fatal(removed, err)
		}
	})
	t.Run("deactivated-and-reparented-area-authority-is-never-cached", func(t *testing.T) {
		geoApply(classifiedgeo.UpdateArea, area, classifiedgeo.AreaUpdate{AreaID: area, ExpectedRevision: 1, Name: "Ondipudur", Active: false})
		if _, err := service.BrowseClassifieds(buyer, ClassifiedSearch{GeographyKind: "NEIGHBORHOOD", GeographyID: area}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("inactive area remained filterable", err)
		}
		orgApply(organization.ReparentGeography, cities[0], organization.ReparentInput{NodeID: cities[0], ExpectedRevision: 1, ParentID: otherState})
		page, err := service.BrowseClassifieds(buyer, ClassifiedSearch{GeographyKind: "DISTRICT", GeographyID: district})
		if err != nil {
			t.Fatal(err)
		}
		for _, ad := range page.Items {
			if ad.Location != nil && ad.Location.CityID == cities[0] {
				t.Fatal("old district continued after city reparent", ad)
			}
		}
	})
	t.Run("business-accounts-cannot-bypass-held-vendor-discovery-through-customer-claims", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'PENDING_REVIEW','Registered business','RETAIL','Demo publisher',false,$4,$4)`, uuid.NewString(), owner.TenantID, owner.Subject, now); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'VENDOR',$2)`, owner.Subject, now); err != nil {
			t.Fatal(err)
		}
		if page, err := service.BrowseClassifieds(buyer, ClassifiedSearch{}); err != nil || len(page.Items) != 0 {
			t.Fatal("business ads were downgraded to personal exposure", page, err)
		}
		if _, _, err := service.CreateClassified(owner, "customer-claim-business-bypass", generic(cities[0], "")); !errors.Is(err, ErrGeographyUnavailable) {
			t.Fatal("unreleased vendor discovery accepted publication", err)
		}
		personal, _, err := service.CreateClassified(buyer, "actual-personal-publisher", generic(cities[0], ""))
		if err != nil || personal.PublisherKind != "USER" {
			t.Fatal(personal, err)
		}
		if page, err := service.BrowseClassifieds(buyer, ClassifiedSearch{}); err != nil || len(page.Items) != 1 || page.Items[0].ID != personal.ID {
			t.Fatal("pure personal publishing was blocked", page, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, buyer.Subject, now); err != nil {
			t.Fatal(err)
		}
		if page, err := service.BrowseClassifieds(owner, ClassifiedSearch{}); err != nil || len(page.Items) != 0 {
			t.Fatal("disabled personal publisher remained indexed", page, err)
		}
	})
}
