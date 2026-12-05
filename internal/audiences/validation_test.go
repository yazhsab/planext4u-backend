package audiences

import "testing"

func TestRulesRequireExplicitScopedCriteriaAndSafeBounds(t *testing.T) {
	if validRule(&Rule{}) {
		t.Fatal("empty implicit-all rule accepted")
	}
	low, high := int64(100), int64(1000)
	days := 30
	valid := Rule{Roles: []string{"DISTRIBUTOR_SALES_REP"}, PrimaryRoleOnly: true, Statuses: []string{"ONLINE"}, Attributes: map[string]string{"segment": "gold"}, Metrics: []Metric{{Key: "monthly_sales_minor", Min: &low, Max: &high}}, MinTenureDays: &days}
	if !validRule(&valid) {
		t.Fatal("valid combined criteria rejected")
	}
	invalid := valid
	invalid.Roles = []string{"SUPER_ADMIN"}
	if validRule(&invalid) {
		t.Fatal("admin role became participant job criterion")
	}
	invalid = valid
	invalid.Metrics = []Metric{{Key: "monthly_sales_minor", Min: &high, Max: &low}}
	if validRule(&invalid) {
		t.Fatal("reversed performance bounds accepted")
	}
	invalid = valid
	invalid.PrimaryOrganizationOnly = true
	if validRule(&invalid) {
		t.Fatal("primary organization flag without hierarchy accepted")
	}
	invalid = valid
	invalid.Roles = []string{"DISTRIBUTOR_SALES_REP", "DISTRIBUTOR_SALES_REP"}
	if validRule(&invalid) {
		t.Fatal("duplicate roles accepted")
	}
}
