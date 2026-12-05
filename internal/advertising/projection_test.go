package advertising

import (
	"errors"
	"math"
	"testing"
)

func TestPRDAdvertisingScenarioTCADS001(t *testing.T) {
	in := ScenarioInput{Impressions: 500_000, AdEvents: 1_000_000, CTRBasisPoints: 200, ECPMMicros: 100_000_000, CPCMicros: 5_000_000, Currency: "INR"}
	got, err := Project(in)
	if err != nil || got.ProjectedClicks != 10_000 || got.ImpressionProjectionMicros != "50000000000" || got.ClickProjectionMicros != "50000000000" || got.CombinedProjectionMicros != "100000000000" || got.RecognizedRevenue || got.Currency != "INR" {
		t.Fatalf("PRD scenario mismatch: %+v, %v", got, err)
	}
	in.AdEvents = math.MaxInt64
	changed, err := Project(in)
	if err != nil || changed != got {
		t.Fatalf("ad event count changed impression CTR scenario: %+v, %v", changed, err)
	}
}

func TestAdvertisingProjectionExactRoundingAndOverflow(t *testing.T) {
	for _, tc := range []struct {
		ecpm int64
		want string
	}{{499, "0"}, {500, "1"}, {1499, "1"}, {1500, "2"}} {
		got, err := Project(ScenarioInput{Impressions: 1, ECPMMicros: tc.ecpm, Currency: "INR"})
		if err != nil || got.CombinedProjectionMicros != tc.want {
			t.Fatalf("rounding %d: %+v, %v", tc.ecpm, got, err)
		}
	}
	got, err := Project(ScenarioInput{Impressions: math.MaxInt64, CTRBasisPoints: 10_000, ECPMMicros: math.MaxInt64, CPCMicros: math.MaxInt64, Currency: "USD"})
	if err != nil || got.ProjectedClicks != math.MaxInt64 || got.CombinedProjectionMicros != "85155662321964850463244304692016733750" {
		t.Fatalf("overflow-safe result: %+v, %v", got, err)
	}
	zero, err := Project(ScenarioInput{Currency: "INR"})
	if err != nil || zero.CombinedProjectionMicros != "0" || zero.RecognizedRevenue {
		t.Fatalf("zero scenario: %+v %v", zero, err)
	}
}

func TestAdvertisingProjectionRejectsInvalidInputs(t *testing.T) {
	for _, in := range []ScenarioInput{
		{Currency: "inr"}, {Currency: "INR", Impressions: -1}, {Currency: "INR", AdEvents: -1},
		{Currency: "INR", CTRBasisPoints: -1}, {Currency: "INR", CTRBasisPoints: 10_001},
		{Currency: "INR", ECPMMicros: -1}, {Currency: "INR", CPCMicros: -1},
	} {
		if _, err := Project(in); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid scenario accepted: %+v, %v", in, err)
		}
	}
}
