package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestAdvertisingGeographyConfigurationIsDisabledWithoutIndependentSetup(t *testing.T) {
	for _, env := range []advertisingCashEnv{nil, {"ADVERTISING_GEOGRAPHIC_REVENUE_ENABLED": "false"}} {
		client, scopes, err := configureAdvertisingGeography(env.lookup, false, nil)
		if client != nil || scopes != nil || err != nil {
			t.Fatal("unexpected default geographic authority", err)
		}
	}
	for _, env := range []advertisingCashEnv{{"ADVERTISING_GEOGRAPHIC_REVENUE_ENABLED": "true"}, {"ADVERTISING_GEOGRAPHIC_REVENUE_ENABLED": "yes"}, {"ADVERTISING_GEOGRAPHY_AUTHORITY_ID": "unapproved"}} {
		if client, _, err := configureAdvertisingGeography(env.lookup, false, nil); err == nil || client != nil {
			t.Fatal("partial geographic setup was admitted")
		}
	}
}

func TestAdvertisingGeographyRequiresThreeDistinctAuthoritiesAndProtectedKeys(t *testing.T) {
	for _, scenario := range []string{"valid", "cash-disabled", "same-authority", "same-key", "same-host", "unsafe-key", "missing-key"} {
		t.Run(scenario, func(t *testing.T) {
			env := advertisingCashTestEnvironment(t)
			cash, scopes, err := configureAdvertisingCash(env.lookup, false)
			if err != nil {
				t.Fatal(err)
			}
			defer cash.CloseIdleConnections()
			key := filepath.Join(t.TempDir(), "geography.key")
			if err := os.WriteFile(key, bytes.Repeat([]byte{0xc3}, 32), 0600); err != nil {
				t.Fatal(err)
			}
			env["ADVERTISING_GEOGRAPHIC_REVENUE_ENABLED"] = "true"
			env["ADVERTISING_GEOGRAPHY_BASE_URL"] = "https://geographic-accounting.example.test"
			env["ADVERTISING_GEOGRAPHY_AUTHORITY_ID"] = "geographic-accounting"
			env["ADVERTISING_GEOGRAPHY_HMAC_KEY_FILE"] = key
			switch scenario {
			case "cash-disabled":
				env[advertisingCashFlag] = "false"
			case "same-authority":
				env["ADVERTISING_GEOGRAPHY_AUTHORITY_ID"] = "publisher-remittances"
			case "same-key":
				env["ADVERTISING_GEOGRAPHY_HMAC_KEY_FILE"] = env[advertisingCashRemitKeyFile]
			case "same-host":
				env["ADVERTISING_GEOGRAPHY_BASE_URL"] = env[advertisingCashRemitURL]
			case "unsafe-key":
				if err := os.Chmod(key, 0644); err != nil {
					t.Fatal(err)
				}
			case "missing-key":
				env["ADVERTISING_GEOGRAPHY_HMAC_KEY_FILE"] = key + "-missing"
			}
			client, bindings, err := configureAdvertisingGeography(env.lookup, false, scopes)
			if scenario != "valid" {
				if err == nil || client != nil || bindings != nil {
					t.Fatal("invalid geographic configuration admitted", err)
				}
				return
			}
			if err != nil || client == nil || bindings == nil {
				t.Fatal("valid independent setup denied", err)
			}
			defer client.CloseIdleConnections()
			binding, ok := bindings(advertisingCashTestTenant, "IN")
			if !ok || binding.GeographicAuthorityID != "geographic-accounting" || binding.Scope != advertisingCashTestScope() {
				t.Fatal("changed cash scope", binding, ok)
			}
			if _, ok := bindings(advertisingCashOtherTenant, "IN"); ok {
				t.Fatal("geographic scope broadened")
			}
		})
	}
}
