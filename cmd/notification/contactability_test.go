package main

import (
	"context"
	"testing"
)

func TestNotificationContactabilityRuntimeIsExplicitAndFailClosed(t *testing.T) {
	for _, value := range []string{"", "false", "true"} {
		enabled, err := notificationContactabilityEnabled(value)
		if err != nil || enabled != (value == "true") {
			t.Fatal("flag parsing changed", value, err)
		}
		if _, _, err = configureNotificationContactability(context.Background(), nil, nil, func(string) (string, bool) { return value, value != "" }); err == nil {
			t.Fatal("missing authority pool accepted")
		}
	}
	for _, value := range []string{"1", "TRUE", "maybe"} {
		if _, err := notificationContactabilityEnabled(value); err == nil {
			t.Fatal("invalid flag accepted", value)
		}
	}
}
