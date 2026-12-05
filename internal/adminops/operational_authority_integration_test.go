//go:build integration

package adminops_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/organization"
	"github.com/yazhsab/planext4u-backend/internal/participants"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
	"github.com/yazhsab/planext4u-backend/internal/qcommercedispatch"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

func TestPostgresOperationalWrappersRequireLiveIndependentApproval(t *testing.T) {
	dsn := os.Getenv("OPERATIONAL_ADMIN_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("OPERATIONAL_ADMIN_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	owner, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	all, err := migrations.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(connection.Conn())
	err = runner.Up(ctx, all, "all")
	connection.Release()
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	configuration.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		_, err := connection.Exec(ctx, "SET ROLE planext4u_admin_runtime")
		return err
	}
	runtime, err := pgxpool.NewWithConfig(ctx, configuration)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	policy, _ := adminpolicy.NewService(runtime, clock)
	org, _ := organization.NewService(runtime, clock)
	geo, _ := commercialgeo.NewService(runtime, clock)
	people, _ := participants.NewService(runtime, clock)
	warehouses, _ := qcommerce.NewService(runtime, clock)
	fallback, _ := adminops.NewPostgresDomainExecutor(runtime, clock)
	orgExecutor, _ := adminops.NewOrganizationExecutor(org, fallback, clock)
	geoExecutor, _ := adminops.NewCommercialGeoExecutor(geo, orgExecutor, clock)
	facilityExecutor, _ := adminops.NewQcommerceExecutor(warehouses, geoExecutor, clock)
	areaService, _ := classifiedgeo.NewService(runtime, clock)
	areaExecutor, _ := adminops.NewClassifiedGeoExecutor(areaService, facilityExecutor, clock)
	policyExecutor, _ := adminpolicy.NewExecutor(policy, fallback)
	participantExecutor, _ := adminops.NewParticipantsExecutor(people, policyExecutor, clock)
	supplierService, _ := supplierterms.NewService(runtime, clock)
	supplierExecutor, _ := adminops.NewSupplierTermsExecutor(supplierService, fallback, clock)
	deliveryPolicyService, _ := qcommercedispatch.NewService(runtime, clock, qcommercedispatch.Options{})
	deliveryPolicyExecutor, _ := adminops.NewQCommerceDispatchExecutor(deliveryPolicyService, supplierExecutor, clock)
	router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainCountry: areaExecutor, adminops.DomainPolicy: participantExecutor, adminops.DomainSettlement: deliveryPolicyExecutor})
	operations, _ := adminops.NewPostgresService(runtime, clock, router)
	operations.SetAuthorizer(policy)
	tenant := uuid.NewString()
	actor := func() adminops.Principal {
		roles := []string{adminpolicy.SuperAdmin}
		return adminops.Principal{TenantID: tenant, Country: "IN", SubjectID: uuid.NewString(), Roles: roles, Capabilities: adminpolicy.DefaultAccess(roles, false).Capabilities, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
	}
	requester, approver, third := actor(), actor(), actor()
	command := func(domain adminops.Domain, action, target string, payload map[string]any) adminops.Command {
		return adminops.Command{Domain: domain, Action: action, TargetID: target, Payload: payload, Reason: "Independently verified operational source authority", CorrelationID: uuid.NewString()}
	}
	apply := func(principal, reviewer adminops.Principal, cmd adminops.Command) {
		t.Helper()
		change, err := operations.Submit(principal, cmd)
		if err != nil || change.Status != adminops.StatusPending || change.Risk != adminops.RiskHigh {
			t.Fatalf("governed submit: %+v %v", change, err)
		}
		if _, err = operations.Approve(principal, change.ID, change.Revision); !errors.Is(err, adminops.ErrFourEyesRequired) {
			t.Fatalf("self approval: %v", err)
		}
		stale := reviewer
		stale.AuthenticatedAt = now.Add(-10 * time.Minute)
		if _, err = operations.Approve(stale, change.ID, change.Revision); !errors.Is(err, adminops.ErrFreshMFARequired) {
			t.Fatalf("stale approval: %v", err)
		}
		if result, err := operations.Approve(reviewer, change.ID, change.Revision); err != nil || result.Status != adminops.StatusExecuted {
			t.Fatalf("independent mutation: %+v %v", result, err)
		}
	}
	hq, country, state, city, facility := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, node := range []struct {
		id, parent, kind, code, name, zone string
		postal                             []string
	}{
		{hq, "", "HQ", "GLOBAL", "Headquarters", "", nil},
		{country, hq, "COUNTRY", "IN", "India", "", nil},
		{state, country, "STATE", "TN", "Tamil Nadu", "SOUTH", nil},
		{city, state, "CITY", "CHENNAI", "Chennai", "", []string{"600001"}},
	} {
		payload := map[string]any{"id": node.id, "parent_id": node.parent, "kind": node.kind, "code": node.code, "name": node.name, "zone_code": node.zone, "postal_codes": node.postal}
		apply(requester, approver, command(adminops.DomainCountry, organization.CreateGeography, node.id, payload))
	}
	apply(requester, approver, command(adminops.DomainCountry, qcommerce.SetFacility, facility, map[string]any{
		"expected_revision": 0, "kind": "WAREHOUSE", "name": "Verified Chennai warehouse", "city_id": city,
		"coordinates":   map[string]any{"latitude_microdegrees": 13000000, "longitude_microdegrees": 80000000},
		"radius_meters": 2000, "postal_codes": []string{"600001"}, "rider_ids": []string{}, "evidence_reference": "site-verification-001", "valid_until": now.Add(30 * 24 * time.Hour), "active": true,
	}))
	view, err := warehouses.Facilities(ctx, tenant, "IN", "", 100)
	if err != nil || len(view.Items) != 1 || view.Items[0].ID != facility {
		t.Fatalf("approved facility was not persisted: %+v %v", view, err)
	}
	member := uuid.NewString()
	if _, err = owner.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, member, tenant, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	apply(requester, approver, command(adminops.DomainPolicy, participants.Register, member, map[string]any{"identity_id": member, "expected_revision": 0, "roles": []string{"RETAILER_OWNER"}, "primary_role": "RETAILER_OWNER", "attributes": map[string]string{}, "metrics": map[string]int64{}}))
	profiles, err := people.Workspace(ctx, tenant, "IN")
	if err != nil || len(profiles.Items) != 1 || profiles.Items[0].Status != participants.Registered {
		t.Fatalf("enrollment skipped Registered state: %+v %v", profiles, err)
	}
	apply(requester, approver, command(adminops.DomainSettlement, supplierterms.PublishPolicy, uuid.NewString(), map[string]any{"expected_revision": 0, "version": "approved-food-supplier-v1", "source_kind": "FOOD", "currency": "INR", "gross_basis": "ITEM_SUBTOTAL", "tax_treatment": supplierterms.NoSupplierWithholding, "tier_rates": []map[string]any{{"tier": "LOCAL_BASIC", "commission_basis_points": 1500}}, "active": true}))
	agreements, err := supplierService.Workspace(ctx, tenant, "IN")
	if err != nil || len(agreements.Policies) != 1 || agreements.Policies[0].TierRates[0].CommissionBasisPoints != 1500 {
		t.Fatalf("independently approved supplier policy: %+v %v", agreements, err)
	}
	apply(requester, approver, command(adminops.DomainSettlement, qcommercedispatch.SetPolicy, uuid.NewString(), map[string]any{"expected_revision": 0, "currency": "INR", "enabled": true, "base_earning_minor": 5000, "per_km_minor": 200, "maximum_earning_minor": 10000, "otp_ttl_seconds": 900}))
	tariffs, err := deliveryPolicyService.Workspace(ctx, tenant, "IN")
	if err != nil || len(tariffs.Policies) != 1 || tariffs.Policies[0].BaseEarningMinor != 5000 {
		t.Fatalf("governed delivery tariff: %+v %v", tariffs, err)
	}
	district := uuid.NewString()
	apply(requester, approver, command(adminops.DomainCountry, classifiedgeo.CreateArea, district, map[string]any{"id": district, "kind": "DISTRICT", "parent_id": state, "code": "CHENNAI_DISTRICT", "name": "Verified Chennai district"}))
	apply(requester, approver, command(adminops.DomainCountry, classifiedgeo.AssignDistrict, city, map[string]any{"city_id": city, "district_id": district, "expected_revision": 0}))
	location, err := areaService.Location(ctx, tenant, "IN", city)
	if err != nil || location.DistrictID != district || !location.DistrictActive {
		t.Fatalf("explicit district registration: %+v %v", location, err)
	}
	pending, err := operations.Submit(requester, command(adminops.DomainCountry, organization.UpdateGeography, city, map[string]any{"node_id": city, "expected_revision": 1, "name": "Unauthorized replacement", "postal_codes": []string{"600001"}, "radius_meters": 0}))
	if err != nil {
		t.Fatal(err)
	}
	apply(approver, third, command(adminops.DomainPolicy, adminpolicy.SetAdminRoles, requester.SubjectID, map[string]any{"subject_id": requester.SubjectID, "expected_revision": 0, "roles": []string{}}))
	if _, err = operations.Approve(approver, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatalf("revoked pending requester reached organization: %v", err)
	}
	path, err := org.GeographyPath(ctx, tenant, "IN", city)
	if err != nil || path[len(path)-1].Name != "Chennai" {
		t.Fatalf("revoked mutation changed canonical geography: %+v %v", path, err)
	}
}
