package franchise

import "testing"

func TestRevenueReferencesRemainUnambiguousAndPreserveCatalogAlias(t *testing.T) {
	const id = "8dbd79dd-79e4-4a77-8f98-610bdb7229ad"
	for _, v := range []ProfitRecord{{OrderID: id}, {SourceKind: SourceCatalog, SourceID: id}, {SourceKind: SourceFood, SourceID: id}, {SourceKind: SourceBooking, SourceID: id}, {SourceKind: SourceAdvertising, SourceID: id}} {
		if !normalizeRecord(&v) || v.SourceID != id {
			t.Fatalf("valid source: %+v", v)
		}
		if (v.OrderID != "") != (v.SourceKind == SourceCatalog) {
			t.Fatalf("non-catalog source acquired catalog alias: %+v", v)
		}
	}
	for _, v := range []ProfitRecord{{SourceID: id}, {SourceKind: "SOCIAL_ESTIMATE", SourceID: id}, {SourceKind: SourceAdvertising, SourceID: id, OrderID: id}, {SourceKind: SourceFood, SourceID: id, OrderID: id}, {SourceKind: SourceCatalog, SourceID: id, OrderID: "91d99130-9477-451e-986b-cad14ba30288"}, {SourceKind: SourceBooking, SourceID: "invalid"}} {
		if normalizeRecord(&v) {
			t.Fatalf("ambiguous source accepted: %+v", v)
		}
	}
}

func TestRevenueAuthorityComparisonKeepsLargeMinorUnitsExact(t *testing.T) {
	if !sameAuthority([]byte(`{"amount":9007199254740991,"scope":"a"}`), []byte(`{"scope":"a","amount":9007199254740991}`)) {
		t.Fatal("equivalent authority changed")
	}
	if sameAuthority([]byte(`{"amount":9007199254740991}`), []byte(`{"amount":9007199254740990}`)) {
		t.Fatal("minor-unit change hidden")
	}
	if sameAuthority([]byte(`{`), []byte(`{}`)) {
		t.Fatal("invalid authority accepted")
	}
}
