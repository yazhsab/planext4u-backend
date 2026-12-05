package financial

import (
	"math"
	"reflect"
	"testing"
)

func TestAllocationPreservesMinorUnitsWithoutMultiplicationOverflow(t *testing.T) {
	for _, tc := range []struct {
		total         int64
		weights, want []int64
	}{
		{1_000_000_000, []int64{4_000_000_000_000, 6_000_000_000_000}, []int64{400_000_000, 600_000_000}},
		{math.MaxInt64, []int64{math.MaxInt64 / 2, math.MaxInt64 / 2, 1}, []int64{math.MaxInt64 / 2, math.MaxInt64 / 2, 1}},
		{7, []int64{1, 1, 1}, []int64{2, 2, 3}},
		{0, []int64{0, 0}, []int64{0, 0}},
		{17, []int64{0, 1}, []int64{0, 17}},
	} {
		got, err := Allocate(tc.total, tc.weights)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("Allocate(%d, %v) = %v, %v; want %v", tc.total, tc.weights, got, err, tc.want)
		}
		var sum int64
		for _, amount := range got {
			sum += amount
		}
		if sum != tc.total {
			t.Fatalf("lost minor units: %d != %d", sum, tc.total)
		}
	}
	for _, tc := range []struct {
		total   int64
		weights []int64
	}{
		{-1, []int64{1}}, {1, nil}, {1, []int64{0}}, {0, []int64{-1}}, {1, []int64{math.MaxInt64, 1}},
	} {
		if _, err := Allocate(tc.total, tc.weights); err == nil {
			t.Fatalf("invalid allocation accepted: %+v", tc)
		}
	}
}
