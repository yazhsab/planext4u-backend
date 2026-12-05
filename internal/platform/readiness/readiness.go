package readiness

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
)

type Check struct {
	Name string
	Run  func(context.Context) error
}

// Failure identifies a static, service-owned dependency label. The underlying
// error is for callers that need to classify the failure, not an HTTP response.
type Failure struct {
	Dependency string
	Err        error
}

func (f *Failure) Error() string { return fmt.Sprintf("%s readiness: %v", f.Dependency, f.Err) }
func (f *Failure) Unwrap() error { return f.Err }

// New builds a fresh, bounded readiness probe for a service. Only one group
// uses the pools at a time. Where the primary pool has more than one connection,
// leave one available for application and worker traffic.
func New(maxConnections int32, checks []Check) func(context.Context) error {
	checks = slices.Clone(checks)
	parallelism := max(1, min(4, int(maxConnections)-1))
	gate := make(chan struct{}, 1)
	return func(ctx context.Context) error {
		select {
		case gate <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			<-gate
			return err
		}

		group, cancel := context.WithCancelCause(ctx)
		done := make(chan error, 1)
		go func() {
			defer cancel(nil)
			var cursor atomic.Int64
			var workers sync.WaitGroup
			for range min(parallelism, len(checks)) {
				workers.Go(func() {
					for group.Err() == nil {
						index := cursor.Add(1) - 1
						if index >= int64(len(checks)) || group.Err() != nil {
							return
						}
						check := checks[index]
						if err := check.Run(group); err != nil {
							cancel(&Failure{Dependency: check.Name, Err: err})
							return
						}
					}
				})
			}
			workers.Wait()
			result := context.Cause(group)
			// Hold the permit until canceled checks actually finish, even when
			// their caller has already received a deadline failure.
			<-gate
			done <- result
		}()

		select {
		case err := <-done:
			if err == nil {
				return ctx.Err()
			}
			return err
		case <-ctx.Done():
			if cause := context.Cause(group); cause != nil {
				return cause
			}
			return ctx.Err()
		}
	}
}
