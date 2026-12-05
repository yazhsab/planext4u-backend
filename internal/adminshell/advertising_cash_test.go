package adminshell

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
)

func TestAdvertisingCashPageSeparatesBankCashAndNettedAccountingBasis(t *testing.T) {
	page := newAdvertisingCashPage([]adreconciliation.Receipt{
		{ChangeID: "netted", Currency: "INR", AmountMinor: 70000, NettedInAmountMinor: 50000},
		{ChangeID: "original", Currency: "INR", AmountMinor: 100000, AdjustedAmountMinor: 50000},
		{ChangeID: "precise-legacy", Currency: "INR", AmountMinor: 9007199254740993},
	}, true)
	if n := page.Items[0]; n.AmountMinor != "70000" || n.NettedInAmountMinor != "50000" || n.GrossAmountMinor != "120000" || n.NetAmountMinor != "120000" || n.AdjustedAmountMinor != "0" {
		t.Fatal("bank cash confused with gross accounting basis", n)
	}
	if o := page.Items[1]; o.AmountMinor != "100000" || o.GrossAmountMinor != "100000" || o.NetAmountMinor != "50000" || o.AdjustedAmountMinor != "50000" || o.NettedInAmountMinor != "0" {
		t.Fatal("correction rewrote original bank cash", o)
	}
	if l := page.Items[2]; l.AmountMinor != "9007199254740993" || l.GrossAmountMinor != l.AmountMinor || l.NetAmountMinor != l.AmountMinor {
		t.Fatal("legacy integer precision changed", l)
	}
}

func TestAdvertisingCashReceiptFieldsMatchPublishedSchema(t *testing.T) {
	raw, err := os.ReadFile("../../api/openapi/admin.openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	item := newAdvertisingCashPage([]adreconciliation.Receipt{{AmountMinor: 70000, NettedInAmountMinor: 50000}}, true).Items[0]
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	properties := document.Components.Schemas["AdvertisingCashReceipt"].Properties
	for field := range fields {
		if _, exists := properties[field]; !exists {
			t.Errorf("actual receipt field %s is missing from the published response schema", field)
		}
	}
	for name, item := range map[string]any{"AdvertisingZeroCashSettlement": advertisingZeroCashView{}, "AdvertisingCashNettingLine": nettingHistoryLineView{SettlementKind: "ZERO_CASH_SETTLEMENT"}, "AdvertisingSplitCreditSettlement": advertisingSplitCreditView{}, "AdvertisingSplitBankCredit": advertisingSplitBankCreditView{}, "AdvertisingSplitCreditDebit": advertisingSplitDebitView{}} {
		data, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		for field := range fields {
			if _, ok := document.Components.Schemas[name].Properties[field]; !ok {
				t.Errorf("actual %s field %s is absent from the published schema", name, field)
			}
		}
	}
}
