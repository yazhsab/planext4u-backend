package main

import (
	"encoding/json"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"strings"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/onboardingreward"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

func TestClassifiedViewerLocationContractExposesOnlyOwnedDisplayFields(t *testing.T) {
	builder := &schemaBuilder{components: map[string]any{}, aliases: aliases(), building: map[string]bool{}}
	builder.schema(typeOf[commercialgeo.DiscoveryViewerPage]())
	schema := builder.components["ClassifiedViewerLocation"].(map[string]any)
	properties := schema["properties"].(map[string]any)
	if len(properties) != 5 {
		t.Fatal("private authority widened the viewer projection", properties)
	}
	for _, name := range []string{"address_id", "label", "locality", "city_id", "city_name"} {
		if _, ok := properties[name]; !ok {
			t.Fatal("missing owned display field", name)
		}
	}
	raw, err := json.Marshal(commercialgeo.DiscoveryViewerLocation{AuthorityFingerprint: "private-authority-proof"})
	if err != nil || strings.Contains(string(raw), "private-authority-proof") || strings.Contains(string(raw), "fingerprint") {
		t.Fatal("private authority leaked from the actual JSON DTO", string(raw), err)
	}
}

func TestTransactionResponseRootsExposePublicAllowlist(t *testing.T) {
	builder := &schemaBuilder{components: map[string]any{}, aliases: aliases(), building: map[string]bool{}}
	for _, root := range rootsForContract("transaction.openapi.json") {
		builder.schema(root)
	}
	raw, err := json.Marshal(builder.components)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"geography_decisions", "qcommerce_route", "facility_id", "rider_ids", "evidence_reference", "address_fingerprint", "commercial_decisions", "assigned_states", "geography_path"} {
		if strings.Contains(string(raw), `"`+private+`"`) {
			t.Fatalf("public contract contains durable authority field %s", private)
		}
	}
	for _, public := range []string{"fulfillment_summary", "facility_label", "cash_wallet_applied", "CashWalletAccount", "CashWalletTopup", "CashWalletEntry"} {
		if !strings.Contains(string(raw), `"`+public+`"`) {
			t.Fatalf("public contract omitted %s", public)
		}
	}
}

func TestPolicyResponseSchemasMatchActualFlattenedJSON(t *testing.T) {
	builder := &schemaBuilder{components: map[string]any{}, aliases: aliases(), building: map[string]bool{}}
	for _, value := range []any{onboardingreward.Policy{}, supplierterms.Policy{}} {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var actual map[string]any
		if err = json.Unmarshal(raw, &actual); err != nil {
			t.Fatal(err)
		}
		var schema map[string]any
		switch value.(type) {
		case onboardingreward.Policy:
			schema = builder.structSchema(typeOf[onboardingreward.Policy]())
		case supplierterms.Policy:
			schema = builder.structSchema(typeOf[supplierterms.Policy]())
		}
		properties := schema["properties"].(map[string]any)
		if len(properties) != len(actual) {
			t.Fatalf("schema differs from encoded policy: properties=%v JSON=%s", properties, raw)
		}
		for _, name := range schema["required"].([]string) {
			if _, exists := actual[name]; !exists {
				t.Fatalf("schema requires nonexistent JSON property %s: %s", name, raw)
			}
		}
	}
	// Previously generated documents must lose the nonexistent wrapper too.
	builder.components["RegistrationRewardPolicy"] = map[string]any{"type": "object", "properties": map[string]any{"PolicyInput": map[string]any{"$ref": "#/components/schemas/PolicyInput"}}, "required": []any{"PolicyInput"}}
	builder.schema(typeOf[onboardingreward.Policy]())
	corrected := builder.components["RegistrationRewardPolicy"].(map[string]any)
	if _, exists := corrected["properties"].(map[string]any)["PolicyInput"]; exists {
		t.Fatal("stale embedded wrapper was retained")
	}
	for _, name := range corrected["required"].([]any) {
		if name == "PolicyInput" {
			t.Fatal("stale wrapper remains required")
		}
	}
}
