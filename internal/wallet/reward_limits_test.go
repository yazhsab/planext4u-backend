package wallet

import (
	"math"
	"testing"
)

func TestRewardBudgetRejectsOverflowAndPreservesBoundary(t *testing.T) {
	if rewardCapExceeded(4, 6, 10) || !rewardCapExceeded(4, 7, 10) || !rewardCapExceeded(4, math.MaxInt64, 10) || !rewardCapExceeded(11, 1, 10) || !rewardCapExceeded(-1, 1, 10) {
		t.Fatal("reward budget did not preserve its exact boundary")
	}
	if rewardCapExceeded(4, math.MaxInt64, 0) {
		t.Fatal("explicitly unlimited policy unexpectedly introduced a cap")
	}
}
