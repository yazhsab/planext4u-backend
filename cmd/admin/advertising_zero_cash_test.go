package main

import "testing"

func TestAdvertisingZeroCashRequiresExplicitIndependentConfiguration(t *testing.T) {
	const flag = "ADVERTISING_ZERO_CASH_SETTLEMENTS_ENABLED"
	for _, env := range []advertisingCashEnv{{flag: "true"}, {flag: "true", advertisingCashFlag: "false"}, {flag: "True"}, {flag: " true"}, {flag: "1"}} {
		if client, scopes, err := configureAdvertisingCash(env.lookup, true); err == nil || client != nil || scopes != nil {
			t.Fatal("non-cash mode accepted incomplete or noncanonical configuration")
		}
	}
	for _, enabled := range []string{"", "false", "true"} {
		env := advertisingCashTestEnvironment(t)
		env[flag] = enabled
		client, scopes, err := configureAdvertisingCash(env.lookup, false)
		if err != nil || client == nil || scopes == nil {
			t.Fatal(err)
		}
		binding, ok := scopes(advertisingCashTestTenant, "IN")
		client.CloseIdleConnections()
		if !ok || binding.ZeroCashEnabled != (enabled == "true") || binding.AdjustmentsEnabled || binding.NettingEnabled {
			t.Fatal("zero-cash configuration altered an unrelated capability")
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
	if b, ok := scopes(scope.TenantID, "SG"); !ok || b.ZeroCashEnabled {
		t.Fatal("zero-cash execution escaped the India scope")
	}
}
