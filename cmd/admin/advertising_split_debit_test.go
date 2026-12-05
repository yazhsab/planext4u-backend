package main

import "testing"

func TestAdvertisingSplitDebitsRequireExplicitIndependentIndiaConfiguration(t *testing.T) {
	const flag = "ADVERTISING_SPLIT_CREDIT_DEBITS_ENABLED"
	for _, env := range []advertisingCashEnv{{flag: "true"}, {flag: "true", advertisingCashFlag: "false"}, {flag: "True"}, {flag: " true"}, {flag: "1"}} {
		if client, scopes, err := configureAdvertisingCash(env.lookup, true); err == nil || client != nil || scopes != nil {
			t.Fatal("physical debit accepted incomplete or noncanonical configuration")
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
		if !ok || b.SplitDebitsEnabled != (enabled == "true") || b.SplitCreditsEnabled || b.AdjustmentsEnabled || b.NettingEnabled || b.ZeroCashEnabled {
			t.Fatal("physical correction depended on incoming settlements or enabled unrelated actions")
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
	if b, ok := scopes(scope.TenantID, "SG"); !ok || b.SplitDebitsEnabled {
		t.Fatal("physical split correction escaped India")
	}
}
