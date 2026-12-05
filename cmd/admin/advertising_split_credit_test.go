package main

import "testing"

func TestAdvertisingSplitCreditsRequireExplicitIndependentIndiaConfiguration(t *testing.T) {
	const flag = "ADVERTISING_SPLIT_CREDIT_SETTLEMENTS_ENABLED"
	for _, env := range []advertisingCashEnv{{flag: "true"}, {flag: "true", advertisingCashFlag: "false"}, {flag: "True"}, {flag: " true"}, {flag: "1"}} {
		if client, scopes, err := configureAdvertisingCash(env.lookup, true); err == nil || client != nil || scopes != nil {
			t.Fatal("split configuration accepted incomplete or noncanonical authority")
		}
	}
	for _, enabled := range []string{"", "false", "true"} {
		env := advertisingCashTestEnvironment(t)
		env[flag] = enabled
		client, scopes, err := configureAdvertisingCash(env.lookup, false)
		if err != nil || client == nil || scopes == nil {
			t.Fatal(err)
		}
		b, ok := scopes(advertisingCashTestTenant, "IN")
		client.CloseIdleConnections()
		if !ok || b.SplitCreditsEnabled != (enabled == "true") || b.NettingEnabled || b.ZeroCashEnabled || b.AdjustmentsEnabled {
			t.Fatal("split flag changed unrelated execution authority")
		}
	}
	env := advertisingCashTestEnvironment(t)
	env[flag] = "true"
	scope := advertisingCashTestScope()
	scope.CountryCode = "SG"
	env[advertisingCashScopeJSON] = advertisingCashTestBindings(t, scope)
	client, scopes, err := configureAdvertisingCash(env.lookup, false)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	if b, ok := scopes(scope.TenantID, "SG"); !ok || b.SplitCreditsEnabled {
		t.Fatal("split execution escaped India")
	}
}
