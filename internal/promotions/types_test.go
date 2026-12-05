package promotions

import (
	"encoding/json"
	"testing"
	"time"
)

func TestDiscountPreservesExactSingleCodeFormulaAndSafeBounds(t *testing.T) {
	s := Scope{"10000000-0000-4000-8000-000000000001", "IN"}
	v := Terms{Code: "LOCAL10", Title: "Local offer", Currency: "INR", DiscountBasisPoints: 1000, StartsAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EndsAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	for _, c := range []struct{ sub, bps, max, want int64 }{{20000, 1000, 0, 2000}, {12900, 10000, 700, 700}, {MaxMinor, 10000, 0, MaxMinor}, {199, 100, 0, 1}, {20000, 1000, 500, 500}} {
		v.DiscountBasisPoints = c.bps
		v.MaximumDiscountMinor = c.max
		actual, e := Discount(s, v, c.sub)
		if e != nil || actual != c.want {
			t.Fatal(c, actual, e)
		}
	}
	v.MinimumSubtotalMinor = 100
	v.DiscountBasisPoints = 1000
	v.MaximumDiscountMinor = 0
	if _, e := Discount(s, v, 99); e != ErrInactive {
		t.Fatal(e)
	}
	for _, mutate := range []func(*Terms){func(v *Terms) { v.Currency = "NGN" }, func(v *Terms) { v.DiscountBasisPoints = 10001 }, func(v *Terms) { v.MaximumDiscountMinor = MaxMinor + 1 }, func(v *Terms) { v.Code = "local 10" }, func(v *Terms) { v.EndsAt = v.StartsAt }} {
		bad := v
		mutate(&bad)
		if _, e := Discount(s, bad, 10000); e != ErrInvalid {
			t.Fatal(bad, e)
		}
	}
}
func TestDraftRequiresEveryExplicitAmountAndRejectsUnknownOrNull(t *testing.T) {
	var v DraftInput
	for _, raw := range []string{`{"expected_revision":0}`, `{"expected_revision":null,"terms":{}}`, `{"expected_revision":0,"terms":{},"auto_budget":1000}`} {
		if decode([]byte(raw), &v, "expected_revision", "terms") {
			t.Fatal(raw)
		}
	}
	raw, _ := json.Marshal(map[string]any{"expected_revision": 0, "terms": map[string]any{}})
	if !decode(raw, &v, "expected_revision", "terms") {
		t.Fatal("outer explicit zero rejected")
	}
}
