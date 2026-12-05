package main

import "testing"

func TestAdvertisingFeeTaxRequiresExplicitCompleteIndiaConfiguration(t *testing.T) {
	const flag = "ADVERTISING_FEE_TAX_STATEMENTS_ENABLED"
	for _, env := range []advertisingCashEnv{{flag: "true"}, {flag: "true", advertisingCashFlag: "false"}, {flag: "True"}, {flag: " true"}, {flag: "1"}} {
		if client, scopes, err := configureAdvertisingCash(env.lookup, true); err == nil || client != nil || scopes != nil {
			t.Fatal("incomplete or noncanonical fee activation accepted")
		}
	}
	for _, enabled := range []string{"", "false", "true"} {
		env := advertisingCashTestEnvironment(t)
		env[flag] = enabled
		client, scopes, err := configureAdvertisingCash(env.lookup, false)
		if err != nil {
			t.Fatal(err)
		}
		b, ok := scopes(advertisingCashTestTenant, "IN")
		client.CloseIdleConnections()
		if !ok || b.FeeTaxEnabled != (enabled == "true") || b.SplitCreditsEnabled || b.SplitDebitsEnabled || b.NettingEnabled || b.ZeroCashEnabled || b.AdjustmentsEnabled {
			t.Fatal("fee activation changed an independent money switch")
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
	if b, ok := scopes(scope.TenantID, "SG"); !ok || b.FeeTaxEnabled {
		t.Fatal("fee activation escaped India")
	}
}
