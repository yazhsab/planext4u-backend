package participants

import "testing"

func TestJobRolesAreDistinctFromAuthenticationAndReportingAuthority(t *testing.T) {
	for _, role := range Roles {
		in := Input{IdentityID: "participant-001", Roles: []string{role}, PrimaryRole: role}
		if !validInput(&in) {
			t.Fatal(role)
		}
	}
	for _, roles := range [][]string{{"SUPER_ADMIN"}, {"NATIONAL_HEAD"}, {"VENDOR"}, {"RETAILER_OWNER", "RETAILER_OWNER"}} {
		in := Input{IdentityID: "participant-001", Roles: roles, PrimaryRole: roles[0]}
		if validInput(&in) {
			t.Fatal("unrecognized or duplicate business role accepted", roles)
		}
	}
	in := Input{IdentityID: "participant-001", Roles: []string{Roles[0]}, PrimaryRole: Roles[1]}
	if validInput(&in) {
		t.Fatal("primary role was not assigned")
	}
	in.PrimaryRole = Roles[0]
	in.Attributes = map[string]string{"bank_account": "sensitive"}
	if validInput(&in) {
		t.Fatal("raw bank details admitted as attributes")
	}
	in.Attributes = map[string]string{}
	in.Metrics = map[string]int64{"monthly_sales_minor": 9007199254740992}
	if validInput(&in) {
		t.Fatal("unsafe integer accepted")
	}
	in.Metrics = map[string]int64{"monthly_sales_minor": 123456}
	if !validInput(&in) {
		t.Fatal("valid performance metric rejected")
	}
}
