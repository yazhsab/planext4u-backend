//go:build integration

package releaseworkload

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

const sustainedEnvironment = "P4U_RELEASE_WORKLOAD_SUSTAINED"
const phaseDrain = 5 * time.Second

type SustainedProfile struct {
	WarmupSeconds   int `json:"warmup_seconds"`
	BaselineSeconds int `json:"baseline_seconds"`
	BurstSeconds    int `json:"burst_seconds"`
	SoakSeconds     int `json:"soak_seconds"`
	BaselineRPS     int `json:"baseline_rps"`
	Workers         int `json:"workers"`
}

func Sustained(t *testing.T) (SustainedProfile, bool) {
	t.Helper()
	var p SustainedProfile
	raw := os.Getenv(sustainedEnvironment)
	if raw == "" {
		return p, false
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil || !p.valid() {
		t.Fatal("invalid local sustained workload profile")
	}
	return p, true
}

func (p SustainedProfile) valid() bool {
	return p.WarmupSeconds >= 0 && p.WarmupSeconds <= 30 &&
		p.BaselineSeconds >= 1 && p.BaselineSeconds <= 120 &&
		p.BurstSeconds >= 1 && p.BurstSeconds <= 60 &&
		p.SoakSeconds >= 0 && p.SoakSeconds <= 900 &&
		p.BaselineRPS >= 1 && p.BaselineRPS <= 200 && p.Workers >= 1 && p.Workers <= 64
}

type sustainedPhase struct {
	name          string
	duration      time.Duration
	twiceRate     int
	latencyBudget time.Duration
}

func (phase sustainedPhase) operations() int {
	const twiceSecond = 2 * time.Second
	return int((phase.duration*time.Duration(phase.twiceRate) + twiceSecond - 1) / twiceSecond)
}

// Plan gives fixtures the exact arrival count and the maximum time allocated
// to the phases so they can provision quotas and keep a single policy window.
func (p SustainedProfile) Plan() (operations int, duration time.Duration) {
	for _, phase := range p.phases(0) {
		operations += phase.operations()
		duration += phase.duration + phaseDrain
	}
	return operations, duration
}

func (p SustainedProfile) phases(budget time.Duration) []sustainedPhase {
	var phases []sustainedPhase
	baseline := p.BaselineRPS * 2
	if p.WarmupSeconds > 0 {
		phases = append(phases, sustainedPhase{"warmup", time.Duration(p.WarmupSeconds) * time.Second, baseline, 0})
	}
	phases = append(phases,
		sustainedPhase{"baseline", time.Duration(p.BaselineSeconds) * time.Second, baseline, budget},
		sustainedPhase{"burst", time.Duration(p.BurstSeconds) * time.Second, p.BaselineRPS * 5, budget},
	)
	if p.SoakSeconds > 0 {
		phases = append(phases, sustainedPhase{"soak", time.Duration(p.SoakSeconds) * time.Second, baseline, budget})
	}
	return phases
}

type sustainedMetric struct {
	Name            string  `json:"name"`
	Phase           string  `json:"phase"`
	Workers         int     `json:"workers"`
	TargetSeconds   float64 `json:"target_seconds"`
	TargetRPS       float64 `json:"target_rps"`
	SuccessfulRPS   float64 `json:"successful_rps"`
	Offered         int     `json:"offered"`
	Successful      int     `json:"successful"`
	Failed          int     `json:"failed"`
	DroppedCapacity int     `json:"dropped_capacity"`
	MissedSchedule  int     `json:"missed_schedule"`
	P95MS           float64 `json:"p95_ms"`
	P99MS           float64 `json:"p99_ms"`
	ElapsedMS       float64 `json:"elapsed_ms"`
	P95BudgetMS     float64 `json:"p95_budget_ms,omitempty"`
}

// RunSustained schedules independent arrivals. A slow service cannot reduce
// the offered load: missed or capacity-limited arrivals fail the phase.
func RunSustained(t *testing.T, ctx context.Context, name string, p SustainedProfile, budget time.Duration, operation func(context.Context, int) error) {
	t.Helper()
	offset := 0
	for _, phase := range p.phases(budget) {
		out, err := measurePhase(ctx, name, phase, p.Workers, func(ctx context.Context, i int) error {
			return operation(ctx, offset+i)
		})
		offset += out.Offered
		payload, jsonErr := json.Marshal(out)
		if jsonErr != nil {
			t.Fatal(jsonErr)
		}
		t.Logf("P4U_RELEASE_METRIC %s", payload)
		if err != nil {
			t.Errorf("%s: %v", out.Name, err)
		}
	}
}

func measurePhase(ctx context.Context, name string, phase sustainedPhase, workers int, operation func(context.Context, int) error) (sustainedMetric, error) {
	const twiceSecond = 2 * time.Second
	count := phase.operations()
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	out := sustainedMetric{
		Name: name + "_" + phase.name, Phase: phase.name, Workers: workers,
		TargetSeconds: phase.duration.Seconds(), TargetRPS: float64(phase.twiceRate) / 2,
		Offered: count, P95BudgetMS: ms(phase.latencyBudget),
	}
	ctx, cancel := context.WithTimeout(ctx, phase.duration+phaseDrain)
	defer cancel()
	type result struct {
		latency time.Duration
		err     error
		started bool
	}
	results := make([]result, count)
	capacity := make(chan struct{}, workers)
	var requests sync.WaitGroup
	start := time.Now()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	wait := func(instant time.Time) bool {
		if ctx.Err() != nil {
			return false
		}
		if remaining := time.Until(instant); remaining > 0 {
			timer.Reset(remaining)
			select {
			case <-ctx.Done():
				return false
			case <-timer.C:
			}
		}
		return true
	}
	for i := range count {
		scheduled := start.Add(time.Duration(i) * twiceSecond / time.Duration(phase.twiceRate))
		if !wait(scheduled) {
			out.MissedSchedule += count - i
			break
		}
		if time.Since(scheduled) >= twiceSecond/time.Duration(phase.twiceRate) {
			out.MissedSchedule++
			continue
		}
		select {
		case capacity <- struct{}{}:
			requests.Go(func() {
				defer func() { <-capacity }()
				request, finish := context.WithTimeout(ctx, phaseDrain)
				defer finish()
				err := operation(request, i)
				results[i] = result{latency: time.Since(scheduled), err: err, started: true}
			})
		default:
			out.DroppedCapacity++
		}
	}
	wait(start.Add(phase.duration))
	requests.Wait()
	elapsed := time.Since(start)
	out.ElapsedMS = ms(elapsed)
	samples := make([]time.Duration, 0, count)
	var firstFailure error
	for i, result := range results {
		if !result.started {
			continue
		}
		if result.err != nil {
			out.Failed++
			if firstFailure == nil {
				firstFailure = fmt.Errorf("operation %d: %w", i, result.err)
			}
			continue
		}
		samples = append(samples, result.latency)
	}
	out.Successful = len(samples)
	out.SuccessfulRPS = float64(out.Successful) / elapsed.Seconds()
	slices.Sort(samples)
	if out.Successful > 0 {
		out.P95MS = ms(samples[(95*out.Successful+99)/100-1])
		out.P99MS = ms(samples[(99*out.Successful+99)/100-1])
	}
	if firstFailure != nil {
		return out, firstFailure
	}
	if ctx.Err() != nil {
		return out, fmt.Errorf("phase deadline: %w", ctx.Err())
	}
	if out.Successful != out.Offered {
		return out, fmt.Errorf("%d of %d planned operations succeeded, %d capacity drops, %d missed arrivals",
			out.Successful, out.Offered, out.DroppedCapacity, out.MissedSchedule)
	}
	if out.P95BudgetMS > 0 && out.P95MS > out.P95BudgetMS {
		return out, fmt.Errorf("p95 %.2f ms exceeds %.2f ms", out.P95MS, out.P95BudgetMS)
	}
	return out, nil
}
