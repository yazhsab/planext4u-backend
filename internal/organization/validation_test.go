package organization

import (
	"reflect"
	"strings"
	"testing"
)

func TestCanonicalPRDRolesAndBranchCardinalities(t *testing.T) {
	roles := RoleDefinitions()
	if len(roles) != 12 {
		t.Fatal(len(roles))
	}
	for i, r := range roles {
		if r.Level != i+1 || r.Code == "" || r.Title == "" || r.Code == "SUPER_ADMIN" {
			t.Fatalf("wrong operational role: %+v", r)
		}
		if (len(r.Directions) == 4) != (r.Level == 2 || r.Level == 6) {
			t.Fatal("NEWS cardinality", r)
		}
		if (len(r.DivisionNumbers) == 4) != (r.Level == 4) {
			t.Fatal("division cardinality", r)
		}
	}
	roles[1].Directions[0] = "MUTATED"
	if RoleDefinitions()[1].Directions[0] != "N" {
		t.Fatal("mutable role registry leaked")
	}
	if roles[0].Title != "National Head" || roles[9].Title != "Field Officer" || roles[10].Title != "Delivery Boy" || roles[11].Title != "End User" {
		t.Fatal("PRD titles changed")
	}
}

func TestGeographyCoordinatesPostalsAndJurisdictions(t *testing.T) {
	zero, maxLat, badLat, maxLng := int64(0), int64(90000000), int64(90000001), int64(180000000)
	if !coordinatesValid(nil, nil, 0) || !coordinatesValid(&maxLat, &maxLng, 1000000) || !coordinatesValid(&zero, &zero, 1) {
		t.Fatal("valid geographic coordinates rejected")
	}
	for _, tc := range []struct {
		lat, lng *int64
		r        int64
	}{{nil, nil, 1}, {&zero, nil, 0}, {nil, &zero, 0}, {&badLat, &zero, 0}, {&zero, &zero, -1}, {&zero, &zero, 1000001}} {
		if coordinatesValid(tc.lat, tc.lng, tc.r) {
			t.Fatalf("invalid coordinate accepted: %+v", tc)
		}
	}
	got, ok := postalCodes([]string{"v6b 1a1", "600001", "V6B-1A1"})
	if !ok || !reflect.DeepEqual(got, []string{"600001", "V6B1A1"}) {
		t.Fatal(got, ok)
	}
	for _, bad := range []string{"", "a", "600/001", "<script>", strings.Repeat("x", 13)} {
		if _, ok = postalCodes([]string{bad}); ok {
			t.Fatal("invalid postal", bad)
		}
	}
	if !geographyEditable("STATE", "Tamil Nadu", "SOUTH", nil, nil, nil, 0) || geographyEditable("CITY", "Chennai", "SOUTH", nil, nil, nil, 0) || geographyEditable("STATE", "Tamil Nadu", "", []string{"600001"}, nil, nil, 0) {
		t.Fatal("geography type/jurisdiction boundary failed")
	}
	if !validName("தமிழ்நாடு") || validName("invalid\nname") || validName(strings.Repeat("a", 161)) {
		t.Fatal("multilingual name validation failed")
	}
}

func TestStrictReportingShapeAndNoCallerAuthorityFields(t *testing.T) {
	const id = "0cf07c82-8d2f-4305-84b4-83591162eab7"
	for level := 1; level <= 12; level++ {
		v := ReportingInput{ID: id, Level: level, GeographyID: id, Name: "Operational team"}
		if level > 1 {
			v.ParentID = id
		}
		if level == 2 || level == 6 {
			v.Direction = "N"
		}
		if level == 4 {
			v.DivisionNumber = 1
		}
		if !reportingShape(v) {
			t.Fatalf("valid level rejected: %+v", v)
		}
	}
	for _, v := range []ReportingInput{{Level: 2, GeographyID: id, Name: "Team", ParentID: id}, {Level: 4, GeographyID: id, Name: "Team", ParentID: id, DivisionNumber: 5}, {Level: 1, GeographyID: id, Name: "Team", ParentID: id}, {Level: 12, GeographyID: id, Name: "Team"}} {
		if reportingShape(v) {
			t.Fatalf("invalid hierarchy accepted: %+v", v)
		}
	}
	var input GeographyInput
	if decode([]byte(`{"global_authority":true}`), &input) {
		t.Fatal("caller could supply global authority")
	}
	if decode([]byte(`{} {}`), &input) {
		t.Fatal("multiple JSON values accepted")
	}
	if validScope(id, "in") || validID("00000000-0000-0000-0000-000000000000") {
		t.Fatal("invalid scope accepted")
	}
}
