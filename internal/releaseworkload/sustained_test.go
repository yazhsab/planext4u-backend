//go:build integration

package releaseworkload

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSustainedProfileUsesTwoAndAHalfTimesBaseline(t *testing.T) {
	p := SustainedProfile{WarmupSeconds: 3, BaselineSeconds: 30, BurstSeconds: 10, SoakSeconds: 20, BaselineRPS: 21, Workers: 16}
	if !p.valid() {
		t.Fatal("valid sustained profile rejected")
	}
	budget := 300 * time.Millisecond
	want := []sustainedPhase{
		{"warmup", 3 * time.Second, 42, 0},
		{"baseline", 30 * time.Second, 42, budget},
		{"burst", 10 * time.Second, 105, budget},
		{"soak", 20 * time.Second, 42, budget},
	}
	got := p.phases(budget)
	if len(got) != len(want) {
		t.Fatalf("got %d phases, want %d", len(got), len(want))
	}
	for i, phase := range got {
		if phase != want[i] {
			t.Fatalf("phase %d: %+v, want %+v", i, phase, want[i])
		}
	}
	if arrivals, bound := p.Plan(); arrivals != 1638 || bound != 83*time.Second {
		t.Fatalf("planned %d arrivals in %v", arrivals, bound)
	}
	p.Workers = 65
	if p.valid() {
		t.Fatal("unbounded workers accepted")
	}
}

func TestSustainedMeasurementIncludesFailuresAndCapacityDrops(t *testing.T) {
	phase := sustainedPhase{"burst", 300 * time.Millisecond, 100, time.Second}
	invalid := errors.New("scope isolation failed")
	var started atomic.Bool
	out, err := measurePhase(t.Context(), "fixture", phase, 1, func(context.Context, int) error {
		time.Sleep(75 * time.Millisecond)
		if !started.Swap(true) {
			return invalid
		}
		return nil
	})
	if !errors.Is(err, invalid) || out.Offered != 15 || out.Failed != 1 || out.DroppedCapacity == 0 || out.Successful == 0 ||
		out.Offered != out.Successful+out.Failed+out.DroppedCapacity+out.MissedSchedule {
		t.Fatalf("unexpected failing measurement: %+v, %v", out, err)
	}
}

func TestSustainedMeasurementGatesLatency(t *testing.T) {
	phase := sustainedPhase{"baseline", 150 * time.Millisecond, 20, time.Millisecond}
	out, err := measurePhase(t.Context(), "fixture", phase, 2, func(context.Context, int) error {
		time.Sleep(15 * time.Millisecond)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "p95") || out.Offered != 2 || out.Successful != 2 || out.P95MS < 15 || out.P99MS < out.P95MS {
		t.Fatalf("unexpected latency measurement: %+v, %v", out, err)
	}
}
