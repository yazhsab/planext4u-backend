package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/adminshell"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
)

func TestRetainedReturnAdminContractsExposeOnlySafeFinancialReview(t *testing.T) {
	builder := &schemaBuilder{components: map[string]any{}, aliases: aliases(), building: map[string]bool{}}
	builder.schema(typeOf[adminshell.RetainedReturnWorkspace]())
	builder.schema(typeOf[franchise.RetainedReturnPreview]())
	raw, err := json.Marshal(builder.components)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"customer_id", "payment_id", "wallet_debit_id", "cash_debit_id", "original_authority", "source_snapshot", "provider_reference", "bank_reference"} {
		if strings.Contains(string(raw), `"`+private+`"`) {
			t.Fatal("private financial proof widened the admin projection", private)
		}
	}
	for _, public := range []string{"RetainedReturnWorkspace", "RetainedReturnJob", "RetainedReturnPreview", "return_fingerprint", "cost_revision", "authority_revision", "retained_revenue_minor", "replacement_batch_id"} {
		if !strings.Contains(string(raw), `"`+public+`"`) {
			t.Fatal("typed review omitted required evidence", public)
		}
	}
	for _, op := range []string{"adminGetRetainedReturnWorkspace", "adminPreviewRetainedReturn"} {
		if _, ok := responseSpecs()[op]; !ok {
			t.Fatal("untyped retained admin response", op)
		}
	}
}
