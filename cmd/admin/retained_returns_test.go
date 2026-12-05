package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestRetainedReturnRuntimeDefaultsOffAndValidatesActivation(t *testing.T) {
	load := func(values map[string]string) (retainedReturnsConfig, error) {
		return loadRetainedReturnsConfig(func(key string) (string, bool) { v, ok := values[key]; return v, ok })
	}
	c, err := load(nil)
	if err != nil || c.enabled || c.interval != 30*time.Second {
		t.Fatal(c, err)
	}
	if err = c.ready(context.Background(), nil); err != nil {
		t.Fatal("disabled module demanded future financial schema", err)
	}
	c, err = load(map[string]string{"FRANCHISE_RETAINED_RETURNS_ENABLED": "true", "FRANCHISE_RETAINED_RETURNS_POLL_INTERVAL": "1m"})
	if err != nil || !c.enabled || c.interval != time.Minute {
		t.Fatal(c, err)
	}
	for _, values := range []map[string]string{{"FRANCHISE_RETAINED_RETURNS_ENABLED": "yes"}, {"FRANCHISE_RETAINED_RETURNS_ENABLED": "TRUE"}, {"FRANCHISE_RETAINED_RETURNS_POLL_INTERVAL": "0s"}, {"FRANCHISE_RETAINED_RETURNS_POLL_INTERVAL": "500ms"}, {"FRANCHISE_RETAINED_RETURNS_POLL_INTERVAL": "6m"}, {"FRANCHISE_RETAINED_RETURNS_POLL_INTERVAL": "bad"}} {
		if _, err = load(values); err == nil {
			t.Fatal("invalid activation accepted", values)
		}
	}
}

type retainedProcessorFunc func(context.Context, int) (int, error)

func (f retainedProcessorFunc) ProcessRetainedReturns(ctx context.Context, limit int) (int, error) {
	return f(ctx, limit)
}
func TestRetainedReturnWorkerIsBoundedAndStopsOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	called := make(chan struct{})
	finished := make(chan struct{})
	p := retainedProcessorFunc(func(operation context.Context, limit int) (int, error) {
		deadline, ok := operation.Deadline()
		if !ok || time.Until(deadline) > 45*time.Second || limit != 20 {
			t.Error("unbounded financial worker", limit, deadline)
		}
		close(called)
		cancel()
		return 0, nil
	})
	go func() {
		defer close(finished)
		retainedReturnsLoop(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), p, time.Second)
	}()
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("worker ignored shutdown")
	}
	retainedReturnsLoop(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), retainedProcessorFunc(func(context.Context, int) (int, error) { t.Fatal("cancelled worker ran"); return 0, nil }), time.Second)
}
