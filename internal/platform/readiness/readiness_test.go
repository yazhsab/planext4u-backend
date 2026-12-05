package readiness

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadinessBoundsWorkersAndChecksEveryDependency(t *testing.T) {
	for _, cfg := range []struct {
		maxConnections int32
		workers        int32
	}{{1, 1}, {3, 2}, {5, 4}, {25, 4}} {
		t.Run(fmt.Sprint(cfg.maxConnections), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var active, peak atomic.Int32
			calls := make([]atomic.Int32, 7)
			entered := make(chan struct{}, len(calls))
			release := make(chan struct{})
			checks := make([]Check, len(calls))
			for index := range checks {
				checks[index] = Check{fmt.Sprint(index), func(ctx context.Context) error {
					calls[index].Add(1)
					defer active.Add(-1)
					current := active.Add(1)
					for previous := peak.Load(); current > previous && !peak.CompareAndSwap(previous, current); previous = peak.Load() {
					}
					entered <- struct{}{}
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}}
			}
			done := make(chan error, 1)
			go func() { done <- New(cfg.maxConnections, checks)(ctx) }()
			for range cfg.workers {
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("readiness checks did not reach expected concurrency")
				}
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := peak.Load(); got != cfg.workers {
				t.Fatalf("peak concurrency = %d, want %d", got, cfg.workers)
			}
			for index := range calls {
				if calls[index].Load() != 1 {
					t.Fatalf("dependency %d did not run exactly once", index)
				}
			}
		})
	}
}

func TestReadinessReleasesCancelledProbeWithoutStartingMoreWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	probe := New(5, []Check{{"current database", func(ctx context.Context) error {
		if calls.Add(1) != 1 {
			return nil
		}
		close(entered)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}}})
	finished := make(chan error, 1)
	go func() { finished <- probe(ctx) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first readiness check never started")
	}
	waiting, expire := context.WithTimeout(ctx, 30*time.Millisecond)
	defer expire()
	if err := probe(waiting); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting probe = %v, want deadline exceeded", err)
	}
	if calls.Load() != 1 {
		t.Fatal("waiting probe started another readiness group")
	}
	close(release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if err := probe(ctx); err != nil || calls.Load() != 2 {
		t.Fatalf("next probe should run fresh checks: calls=%d, err=%v", calls.Load(), err)
	}
}

func TestReadinessRejectsRevokedAuthorityWithoutReusingSuccess(t *testing.T) {
	revoked := errors.New("owner read permission revoked")
	var denied atomic.Bool
	var canceled atomic.Bool
	otherCheckRunning := make(chan struct{}, 1)
	probe := New(5, []Check{
		{"account export", func(ctx context.Context) error {
			if !denied.Load() {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-otherCheckRunning:
				return revoked
			}
		}},
		{"inventory", func(ctx context.Context) error {
			if !denied.Load() {
				return nil
			}
			otherCheckRunning <- struct{}{}
			<-ctx.Done()
			canceled.Store(true)
			return ctx.Err()
		}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := probe(ctx); err != nil {
		t.Fatal(err)
	}
	denied.Store(true)
	if err := probe(ctx); !errors.Is(err, revoked) || !strings.Contains(err.Error(), "account export readiness") {
		t.Fatalf("revoked authority returned %v", err)
	}
	if !canceled.Load() {
		t.Fatal("failure left another readiness check running")
	}
	denied.Store(false)
	if err := probe(ctx); err != nil {
		t.Fatalf("restored authority did not recover readiness: %v", err)
	}
}

func TestReadinessReturnsAtDeadlineWhileAnUnresponsiveCheckDrains(t *testing.T) {
	parent, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	entered := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var calls atomic.Int32
	probe := New(1, []Check{{"slow storage", func(context.Context) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return nil
	}}})

	probing, cancel := context.WithCancel(parent)
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- probe(probing) }()
	select {
	case <-entered:
	case <-parent.Done():
		t.Fatal("check did not start")
	}
	cancel()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled probe returned %v", err)
		}
	case <-parent.Done():
		t.Fatal("probe waited for the check to return")
	}

	waiting, expire := context.WithTimeout(parent, 20*time.Millisecond)
	defer expire()
	if err := probe(waiting); !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 1 {
		t.Fatalf("overlapping probe returned %v and ran %d checks", err, calls.Load())
	}
	close(release)
	if err := probe(parent); err != nil || calls.Load() != 2 {
		t.Fatalf("fresh probe returned %v and ran %d checks", err, calls.Load())
	}
}
