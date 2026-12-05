package main

import (
	"context"
	"errors"
	"testing"
)

type activityProbe struct {
	calls int
	err   error
}

func (p *activityProbe) EnableNewActivity(context.Context) error { p.calls++; return p.err }
func TestAdminProspectiveActivityRequiresExplicitPairedAuthority(t *testing.T) {
	for _, raw := range []string{"", "false", " true ", "invalid"} {
		t.Run(raw, func(t *testing.T) {
			a, b := &activityProbe{}, &activityProbe{}
			err := configureAdminNewActivity(context.Background(), func(string) (string, bool) { return raw, raw != "" }, a, b)
			if raw == "invalid" {
				if err == nil || a.calls != 0 {
					t.Fatal(err, a.calls)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if raw == " true " {
				want = 1
			}
			if a.calls != want || b.calls != want {
				t.Fatal(a.calls, b.calls)
			}
		})
	}
	failed := &activityProbe{err: errors.New("restricted function unavailable")}
	later := &activityProbe{}
	if err := configureAdminNewActivity(context.Background(), func(string) (string, bool) { return "true", true }, failed, later); err == nil || failed.calls != 1 || later.calls != 0 {
		t.Fatal("source outage silently fell back", err, failed.calls, later.calls)
	}
	if err := configureAdminNewActivity(context.Background(), func(string) (string, bool) { return "true", true }); err == nil {
		t.Fatal("enabled without any paired authority")
	}
}
