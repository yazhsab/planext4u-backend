package main

import "testing"

func TestAdvertisingNettingRequiresExplicitCanonicalConfiguration(t *testing.T) {
	const flag = "ADVERTISING_CASH_NETTING_ENABLED"
	for _, env := range []advertisingCashEnv{
		{flag: "true"}, {flag: "true", advertisingCashFlag: "false"},
		{flag: "True"}, {flag: " true"}, {flag: "0"},
	} {
		if client, scopes, err := configureAdvertisingCash(env.lookup, true); err == nil || client != nil || scopes != nil {
			t.Fatal("netting accepted missing cash authorities or a noncanonical flag")
		}
	}
	env := advertisingCashTestEnvironment(t)
	for _, enabled := range []bool{false, true} {
		env[flag] = "false"
		if enabled {
			env[flag] = "true"
		}
		client, scopes, err := configureAdvertisingCash(env.lookup, false)
		if err != nil || client == nil || scopes == nil {
			t.Fatal(err)
		}
		b, ok := scopes(advertisingCashTestTenant, "IN")
		client.CloseIdleConnections()
		if !ok || b.NettingEnabled != enabled || b.AdjustmentsEnabled {
			t.Fatal("netting configuration changed an unrelated cash capability", b.NettingEnabled, b.AdjustmentsEnabled)
		}
	}
}
