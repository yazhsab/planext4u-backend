package contracts

import (
	"encoding/json"
	"os"
	"testing"
)

func TestRetainedCostContractRequiresFiveExplicitNonnullableInputs(t *testing.T) {
	raw, err := os.ReadFile("../../api/openapi/admin.openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err = json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	schemas := spec["components"].(map[string]any)["schemas"].(map[string]any)
	costs := schemas["RetainedReturnCosts"].(map[string]any)
	props := costs["properties"].(map[string]any)
	if len(props) != 5 || len(costs["required"].([]any)) != 5 || costs["additionalProperties"] != false {
		t.Fatal("retained costs can be omitted or widened", costs)
	}
	for _, name := range []string{"cogs_minor", "supplier_payables_minor", "operating_expenses_minor", "delivery_subsidies_minor", "taxes_minor"} {
		field := props[name].(map[string]any)
		if field["type"] != "integer" || field["minimum"] != float64(0) || field["default"] != nil || field["nullable"] == true || field["anyOf"] != nil {
			t.Fatal("explicit cost became inferred, fractional or nullable", name, field)
		}
	}
	paths := spec["paths"].(map[string]any)
	for _, path := range []string{"/admin/api/v1/franchise/retained-returns", "/admin/api/v1/franchise/retained-returns/{source_id}/preview"} {
		op := paths[path].(map[string]any)["get"].(map[string]any)
		if op["x-planext4u-mfa-required"] != true {
			t.Fatal("financial read omitted MFA", path)
		}
		for _, status := range []string{"401", "403", "422", "503"} {
			if op["responses"].(map[string]any)[status] == nil {
				t.Fatal("missing safe read outcome", path, status)
			}
		}
	}
}
