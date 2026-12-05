//go:build integration

package classifiedgeo

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/organization"
	"os"
	"sync"
	"testing"
	"time"
)

func TestPostgresClassifiedGeographyExplicitBoundariesReplayRevocationAndIsolation(t *testing.T) {
	raw := os.Getenv("CLASSIFIED_GEO_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("CLASSIFIED_GEO_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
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
	connection, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(connection.Conn())
	err = runner.Up(ctx, all, "all")
	connection.Release()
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
	admin, public := restricted("planext4u_admin_runtime"), restricted("planext4u_local_verticals_runtime")
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	service, _ := NewService(admin, clock)
	reader, _ := NewService(public, clock)
	org, _ := organization.NewService(admin, clock)
	a := Authorization{TenantID: uuid.NewString(), Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verified explicit district and neighborhood setup"}
	orgApply := func(action, target string, v any) {
		t.Helper()
		raw, _ := json.Marshal(v)
		if err := org.Apply(ctx, organization.Authorization{TenantID: a.TenantID, Country: a.Country, RequestedBy: a.RequestedBy, ApprovedBy: a.ApprovedBy, ChangeID: uuid.NewString(), Reason: a.Reason, GlobalAuthority: true}, action, target, raw); err != nil {
			t.Fatal(action, err)
		}
	}
	apply := func(action, target string, v any) Authorization {
		t.Helper()
		auth := a
		auth.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(v)
		if err := service.Apply(ctx, auth, action, target, raw); err != nil {
			t.Fatal(action, err)
		}
		return auth
	}
	hq, country, state, otherState, city, otherCity := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	orgApply(organization.CreateGeography, hq, organization.GeographyInput{ID: hq, Kind: "HQ", Name: "Global headquarters"})
	orgApply(organization.CreateGeography, country, organization.GeographyInput{ID: country, ParentID: hq, Kind: "COUNTRY", Code: "IN", Name: "India"})
	for _, v := range []organization.GeographyInput{{ID: state, ParentID: country, Kind: "STATE", Code: "TN", Name: "Tamil Nadu", ZoneCode: "SOUTH"}, {ID: otherState, ParentID: country, Kind: "STATE", Code: "KA", Name: "Karnataka", ZoneCode: "SOUTH"}, {ID: city, ParentID: state, Kind: "CITY", Code: "COIMBATORE", Name: "Coimbatore"}, {ID: otherCity, ParentID: otherState, Kind: "CITY", Code: "BENGALURU", Name: "Bengaluru"}} {
		orgApply(organization.CreateGeography, v.ID, v)
	}
	district, neighborhood := uuid.NewString(), uuid.NewString()
	create := AreaInput{ID: district, Kind: "DISTRICT", ParentID: state, Code: "COIMBATORE_DISTRICT", Name: "Coimbatore District"}
	auth := apply(CreateArea, district, create)
	payload, _ := json.Marshal(create)
	var wg sync.WaitGroup
	failures := make(chan error, 10)
	for range 10 {
		wg.Add(1)
		go func() { defer wg.Done(); failures <- service.Apply(ctx, auth, CreateArea, district, payload) }()
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	create.Name = "Changed replay"
	changed, _ := json.Marshal(create)
	if err = service.Apply(ctx, auth, CreateArea, district, changed); !errors.Is(err, ErrConflict) {
		t.Fatal("changed replay accepted", err)
	}
	apply(CreateArea, neighborhood, AreaInput{ID: neighborhood, Kind: "NEIGHBORHOOD", ParentID: city, Code: "ONDIPUDUR", Name: "Ondipudur"})
	apply(AssignDistrict, city, DistrictInput{CityID: city, DistrictID: district})
	for _, service := range []*Service{service, reader} {
		if err = service.Ready(ctx); err != nil {
			t.Fatal(err)
		}
	}
	location, err := Resolve(ctx, public, a.TenantID, "IN", city, neighborhood)
	if err != nil || location.DistrictID != district || !location.DistrictActive || location.NeighborhoodName != "Ondipudur" || location.AssignmentRevision != 1 || location.DistrictRevision != 1 || location.ZoneCode != "SOUTH" {
		t.Fatal(location, err)
	}
	t.Run("strict-scope-and-hierarchy", func(t *testing.T) {
		for _, v := range []struct{ tenant, country, city, area string }{{uuid.NewString(), "IN", city, neighborhood}, {a.TenantID, "NG", city, neighborhood}, {a.TenantID, "IN", otherCity, neighborhood}} {
			if _, err := Resolve(ctx, public, v.tenant, v.country, v.city, v.area); !errors.Is(err, ErrUnavailable) {
				t.Fatal("scope escaped", v, err)
			}
		}
		bad := a
		bad.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(DistrictInput{CityID: otherCity, DistrictID: district})
		if err := service.Apply(ctx, bad, AssignDistrict, otherCity, raw); !errors.Is(err, ErrConflict) {
			t.Fatal("cross-state district accepted", err)
		}
		raw, _ = json.Marshal(AreaInput{ID: uuid.NewString(), Kind: "NEIGHBORHOOD", ParentID: state, Code: "WRONG", Name: "Wrong parent"})
		var input AreaInput
		json.Unmarshal(raw, &input)
		bad.ChangeID = uuid.NewString()
		if err := service.Apply(ctx, bad, CreateArea, input.ID, raw); !errors.Is(err, ErrConflict) {
			t.Fatal("skipped canonical level accepted", err)
		}
		bad.ChangeID = uuid.NewString()
		bad.ApprovedBy = bad.RequestedBy
		if err := service.Apply(ctx, bad, CreateArea, input.ID, raw); !errors.Is(err, ErrForbidden) {
			t.Fatal("self approval accepted", err)
		}
	})
	t.Run("public-options-pagination-and-no-mutation", func(t *testing.T) {
		first, err := reader.Options(ctx, a.TenantID, "IN", "STATE", "", "", 1)
		if err != nil || len(first.Items) != 1 || first.NextCursor == "" {
			t.Fatal(first, err)
		}
		second, err := reader.Options(ctx, a.TenantID, "IN", "STATE", "", first.NextCursor, 1)
		if err != nil || len(second.Items) != 1 || second.Items[0].ID == first.Items[0].ID || second.NextCursor != "" {
			t.Fatal(second, err)
		}
		area, err := reader.Options(ctx, a.TenantID, "IN", "NEIGHBORHOOD", city, "", 20)
		if err != nil || len(area.Items) != 1 || area.Items[0].ID != neighborhood {
			t.Fatal(area, err)
		}
		if _, err = public.Exec(ctx, `UPDATE configuration.geography_areas SET active=false WHERE id=$1`, neighborhood); err == nil {
			t.Fatal("public reader could mutate canonical area")
		}
		if _, err = admin.Exec(ctx, `DELETE FROM configuration.classified_geo_commands WHERE change_id=$1`, auth.ChangeID); err == nil {
			t.Fatal("governance history mutable")
		}
	})
	t.Run("revision-deactivation-and-current-canonical-reparent-fail-closed", func(t *testing.T) {
		apply(UpdateArea, district, AreaUpdate{AreaID: district, ExpectedRevision: 1, Name: "Coimbatore District", Active: false})
		inactive, err := Resolve(ctx, public, a.TenantID, "IN", city, neighborhood)
		if err != nil || inactive.DistrictID != "" || inactive.DistrictActive {
			t.Fatal("disabled district remained authoritative", inactive, err)
		}
		stale := a
		stale.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(AreaUpdate{AreaID: district, ExpectedRevision: 1, Name: "Stale rename", Active: true})
		if err = service.Apply(ctx, stale, UpdateArea, district, raw); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		apply(UpdateArea, district, AreaUpdate{AreaID: district, ExpectedRevision: 2, Name: "Coimbatore District", Active: true})
		orgApply(organization.ReparentGeography, city, organization.ReparentInput{NodeID: city, ExpectedRevision: 1, ParentID: otherState})
		restarted, _ := NewService(public, clock)
		if err = restarted.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		moved, err := Resolve(ctx, public, a.TenantID, "IN", city, neighborhood)
		if err != nil || moved.StateID != otherState || moved.DistrictID != "" || moved.DistrictActive {
			t.Fatal("old state assignment survived city move", moved, err)
		}
		apply(AssignDistrict, city, DistrictInput{CityID: city, ExpectedRevision: 1})
		apply(UpdateArea, neighborhood, AreaUpdate{AreaID: neighborhood, ExpectedRevision: 1, Name: "Ondipudur", Active: false})
		if _, err = Resolve(ctx, public, a.TenantID, "IN", city, neighborhood); !errors.Is(err, ErrUnavailable) {
			t.Fatal("disabled neighborhood remained publishable", err)
		}
	})
	for _, migration := range all {
		if migration.Service != "configuration" || migration.Version != 11 {
			continue
		}
		tx, _ := pool.Begin(ctx)
		_, err = tx.Exec(ctx, migration.Down)
		if err == nil {
			_, err = tx.Exec(ctx, migration.Up)
		}
		tx.Rollback(ctx)
		if err != nil {
			t.Fatal("registry rollback/upgrade", err)
		}
	}
}
