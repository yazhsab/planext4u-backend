package main

import (
	"context"
	"errors"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/order"
)

func TestCarrierRuntimeUsesOnlyExplicitScopedMetadata(t *testing.T) {
	tenant := "afc1e0db-73cf-40b3-9927-33590133da0b"
	valid := `[{"authority_id":"synthetic-carrier","generation_id":"2d1b3f71-c5ba-4de4-af92-20165cdd8731","tenant_id":"` + tenant + `","country":"IN"}]`
	cases := []struct {
		name    string
		values  map[string]string
		enabled bool
		invalid bool
	}{
		{name: "off by default"},
		{name: "explicitly off", values: map[string]string{"CARRIER_PRODUCT_DELIVERY_ENABLED": "false"}},
		{name: "complete", values: map[string]string{"CARRIER_PRODUCT_DELIVERY_ENABLED": "true", "CARRIER_PRODUCT_GENERATIONS": valid}, enabled: true},
		{name: "misplaced callback role", values: map[string]string{"CARRIER_CALLBACK_DATABASE_URL_FILE": "isolated-listener-only"}, invalid: true},
		{name: "metadata does not activate", values: map[string]string{"CARRIER_PRODUCT_GENERATIONS": valid}, invalid: true},
		{name: "enabled without metadata", values: map[string]string{"CARRIER_PRODUCT_DELIVERY_ENABLED": "true"}, invalid: true},
		{name: "unrecognized enabled value", values: map[string]string{"CARRIER_PRODUCT_DELIVERY_ENABLED": "1"}, invalid: true},
		{name: "unsupported country", values: map[string]string{"CARRIER_PRODUCT_DELIVERY_ENABLED": "true", "CARRIER_PRODUCT_GENERATIONS": `[{"country":"NG","tenant_id":"` + tenant + `"}]`}, invalid: true},
		{name: "reject key in metadata", values: map[string]string{"CARRIER_PRODUCT_DELIVERY_ENABLED": "true", "CARRIER_PRODUCT_GENERATIONS": `[{"signing_key":"must not load"}]`}, invalid: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			config, err := loadCarrierRuntimeConfig(func(key string) (string, bool) {
				value, ok := test.values[key]
				return value, ok
			}, tenant, []string{"IN"})
			if (err != nil) != test.invalid || config.Enabled != test.enabled || config.RequireCheckoutFunding != test.enabled {
				t.Fatalf("unexpected carrier runtime admission: enabled=%t err=%v", config.Enabled, err)
			}
			if !config.Enabled && !test.invalid {
				runtime, err := openCarrierRuntime(config, nil, nil)
				if err != nil || runtime != nil {
					t.Fatal("dormant carrier runtime required dependencies")
				}
			}
		})
	}
}

type carrierPageFunc func(context.Context, order.CarrierRecoveryScope, string, int) (order.CarrierRecoveryPage, error)

func (f carrierPageFunc) RecoverPage(ctx context.Context, scope order.CarrierRecoveryScope, after string, limit int) (order.CarrierRecoveryPage, error) {
	return f(ctx, scope, after, limit)
}

func TestCarrierRecoveryScheduleKeepsScopesAndRetriesIndependently(t *testing.T) {
	type step struct {
		scope, cursor, next string
		fail                bool
	}
	steps := []step{{"a", "", "first", false}, {"b", "", "ignored", true}, {"a", "first", "", false},
		{"b", "", "second", false}, {"a", "", "", false}, {"b", "second", "", false}}
	schedule := carrierRecoverySchedule{scopes: []order.CarrierRecoveryScope{{AuthorityID: "a"}, {AuthorityID: "b"}}, cursors: make([]string, 2)}
	call := 0
	owner := carrierPageFunc(func(_ context.Context, scope order.CarrierRecoveryScope, cursor string, limit int) (order.CarrierRecoveryPage, error) {
		want := steps[call]
		call++
		if scope.AuthorityID != want.scope || cursor != want.cursor || limit != 10 {
			t.Fatalf("scope/cursor changed between bounded recovery turns: call=%d scope=%s cursor=%s limit=%d", call, scope.AuthorityID, cursor, limit)
		}
		var err error
		if want.fail {
			err = errors.New("synthetic outage")
		}
		return order.CarrierRecoveryPage{NextCursor: want.next}, err
	})
	for _, want := range steps {
		if _, err := schedule.step(context.Background(), owner); (err != nil) != want.fail {
			t.Fatalf("unexpected recovery error: %v", err)
		}
	}
}
