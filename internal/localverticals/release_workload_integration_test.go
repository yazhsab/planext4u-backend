//go:build integration

package localverticals

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/organization"
	"github.com/yazhsab/planext4u-backend/internal/releaseworkload"
)

func TestPostgresReleaseClassifiedFilteringWorkload(t *testing.T) {
	runClassifiedFilteringWorkload(t, false)
}

func TestPostgresReleaseClassifiedEdgeWorkload(t *testing.T) {
	runClassifiedFilteringWorkload(t, true)
}

func runClassifiedFilteringWorkload(t *testing.T, throughGateway bool) {
	t.Helper()
	profile, sustained := releaseworkload.Sustained(t)
	ctx, root := releaseworkload.Database(t)
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_local_verticals_runtime")
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	tenant, subject, viewer := uuid.NewString(), uuid.NewString(), uuid.NewString()
	owner := Actor{TenantID: tenant, Country: "IN", Subject: subject, Roles: []string{"CUSTOMER"}}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	fixtureSubjects := []string{subject}
	if !throughGateway {
		fixtureSubjects = append(fixtureSubjects, viewer)
	}
	for _, id := range fixtureSubjects {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, id, tenant, now)
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'CUSTOMER',$2)`, id, now)
	}
	exec(`INSERT INTO local_verticals.policies(tenant_id,country,version,currency,estimator_version,review_terms,classified_lifetime_seconds,feature_lifetime_seconds,report_review_threshold,updated_at)
	VALUES($1,'IN','synthetic-load','INR','unavailable',ARRAY['manual-review'],2592000,604800,2,$2)`, tenant, now)

	org, err := organization.NewService(admin, clock)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := classifiedgeo.NewService(admin, clock)
	if err != nil {
		t.Fatal(err)
	}
	hq, country, state, city, neighborhood, nearby := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	requester, approver := uuid.NewString(), uuid.NewString()
	for _, geo := range []organization.GeographyInput{
		{ID: hq, Kind: "HQ", Name: "Synthetic headquarters"},
		{ID: country, Kind: "COUNTRY", ParentID: hq, Code: "IN", Name: "India"},
		{ID: state, Kind: "STATE", ParentID: country, Code: "TN", Name: "Tamil Nadu", ZoneCode: "SOUTH"},
		{ID: city, Kind: "CITY", ParentID: state, Code: "COIMBATORE", Name: "Coimbatore"},
	} {
		body, _ := json.Marshal(geo)
		auth := organization.Authorization{TenantID: tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: requester, ApprovedBy: approver, Reason: "Synthetic load geography authority", GlobalAuthority: true}
		if err = org.Apply(ctx, auth, organization.CreateGeography, geo.ID, body); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{neighborhood, nearby} {
		area := classifiedgeo.AreaInput{ID: id, Kind: "NEIGHBORHOOD", ParentID: city, Code: []string{"ONDIPUDUR", "SINGANALLUR"}[i], Name: []string{"Ondipudur", "Singanallur"}[i]}
		body, _ := json.Marshal(area)
		auth := classifiedgeo.Authorization{TenantID: tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: requester, ApprovedBy: approver, Reason: "Synthetic load neighborhood authority"}
		if err = registry.Apply(ctx, auth, classifiedgeo.CreateArea, id, body); err != nil {
			t.Fatal(err)
		}
	}
	key := sha256.Sum256([]byte("synthetic-classified-release-load-key"))
	service, err := NewPostgresService(runtime, clock, key[:])
	if err != nil {
		t.Fatal(err)
	}
	service.EnableClassifiedGeography()
	if err = service.ClassifiedGeographyReady(ctx); err != nil {
		t.Fatal(err)
	}
	wanted := make(map[string]bool, 12)
	for i := range 60 {
		area := nearby
		if i < 12 {
			area = neighborhood
		}
		item, _, err := service.CreateClassified(owner, "load-classified-"+uuid.NewString(), ClassifiedRequest{
			Category: "FURNITURE", Title: "Synthetic wooden desk", Description: "A synthetic desk listing for this isolated fixture.", Price: Money{AmountMinor: 120000, Currency: "INR"},
			Locality: "Ondipudur Coimbatore", Contact: "+919876543210", CityID: city, NeighborhoodID: area,
		})
		if err != nil {
			t.Fatal(err)
		}
		if area == neighborhood {
			wanted[item.ID] = true
		}
	}
	handler, err := NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	metric, planned := "classified_filter_http", 96
	var edge *releaseworkload.Edge
	var request func(context.Context, string, *json.RawMessage) (int, error)
	if throughGateway {
		if sustained {
			var duration time.Duration
			planned, duration = profile.Plan()
			if duration > 14*time.Minute {
				t.Fatal("classified edge profile exceeds the signed-session validation window")
			}
		}
		metric = "classified_edge_filter_http"
		edge = releaseworkload.NewEdge(t, ctx, root, handler, "/v1/classifieds", tenant, viewer, uuid.NewString(), planned)
		request = func(ctx context.Context, path string, wire *json.RawMessage) (int, error) {
			response, err := edge.Request(ctx, releaseworkload.EdgeRequest{Method: http.MethodGet, Path: path})
			*wire = response.Body
			return response.Status, err
		}
	} else {
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		scope := releaseworkload.Scope{Tenant: tenant, Country: "IN", Subject: viewer, Roles: "CUSTOMER"}
		request = func(ctx context.Context, path string, wire *json.RawMessage) (int, error) {
			return releaseworkload.Request(ctx, server, http.MethodGet, path, scope, nil, wire)
		}
	}
	path := "/v1/classifieds/listings?geography_kind=NEIGHBORHOOD&geography_id=" + neighborhood + "&category=FURNITURE&limit=6"
	read := func(ctx context.Context, suffix string) (PublicClassifiedPage, error) {
		var page PublicClassifiedPage
		var wire json.RawMessage
		status, err := request(ctx, path+suffix, &wire)
		if err != nil || status != http.StatusOK {
			return page, fmt.Errorf("classified response HTTP %d, %v", status, err)
		}
		if strings.Contains(string(wire), subject) || strings.Contains(string(wire), "9876543210") {
			return page, fmt.Errorf("classified public response contained private fixture fields")
		}
		err = json.Unmarshal(wire, &page)
		return page, err
	}
	first, err := read(ctx, "")
	if err != nil || len(first.Items) != 6 || first.NextCursor == "" {
		t.Fatal("first page fixture did not return a cursor", err)
	}
	second, err := read(ctx, "&cursor="+first.NextCursor)
	if err != nil || len(second.Items) != 6 || second.NextCursor != "" {
		t.Fatal("second page fixture did not exhaust matches", err)
	}
	seen := map[string]bool{}
	for _, item := range append(first.Items, second.Items...) {
		if !wanted[item.ID] || seen[item.ID] {
			t.Fatal("neighborhood filter returned a duplicate or out-of-boundary listing")
		}
		seen[item.ID] = true
	}
	readPage := func(ctx context.Context, i int) error {
		suffix, expected := "", first
		if i%2 == 1 {
			suffix, expected = "&cursor="+first.NextCursor, second
		}
		actual, err := read(ctx, suffix)
		if err != nil {
			return err
		}
		if len(actual.Items) != len(expected.Items) || actual.NextCursor != expected.NextCursor {
			return fmt.Errorf("classified pagination changed during concurrent reads")
		}
		for j, item := range actual.Items {
			if item.ID != expected.Items[j].ID || !wanted[item.ID] || item.GeographyStatus != "REGISTERED" {
				return fmt.Errorf("classified filter escaped canonical neighborhood")
			}
		}
		return nil
	}
	if edge != nil {
		edge.CheckAuthority(t, ctx, root, releaseworkload.EdgeAuthorityScenario{
			Request:       releaseworkload.EdgeRequest{Method: http.MethodGet, Path: path},
			PrimaryStatus: http.StatusOK,
			OtherStatus:   http.StatusOK,
			Recover: func() {
				for i := range 2 {
					if err := readPage(ctx, i); err != nil {
						t.Fatal("recovered edge page changed:", err)
					}
				}
			},
		})
	}
	if sustained {
		releaseworkload.RunSustained(t, t.Context(), metric, profile, 300*time.Millisecond, readPage)
	} else {
		releaseworkload.Run(t, ctx, metric, planned, 8, 300*time.Millisecond, readPage)
	}
	if edge != nil {
		edge.CheckMeasuredRequests(t, planned, map[string]any{"identity_recovery_restored_exact_pages": true})
	}
}
