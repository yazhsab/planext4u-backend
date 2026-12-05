package main

import "testing"

func TestCarrierCallbackDefaultOffAndLoopback(t *testing.T) {
	settings := map[string]string{}
	lookup := func(key string) (string, bool) { value, found := settings[key]; return value, found }
	if cfg, err := loadConfig(lookup); err != nil || cfg.enabled {
		t.Fatalf("default carrier listener must be disabled: %v", err)
	}
	settings["CARRIER_CALLBACK_ENABLED"] = "true"
	settings["CARRIER_CALLBACK_DATABASE_URL_FILE"] = "/run/secrets/carrier-database"
	settings["CARRIER_CALLBACK_ACCOUNTS_FILE"] = "/run/secrets/carrier-accounts"
	for _, address := range []string{"", "127.0.0.1:8095", "[::1]:8095"} {
		settings["HTTP_ADDRESS"] = address
		if cfg, err := loadConfig(lookup); err != nil || !cfg.enabled {
			t.Fatalf("loopback address %q was rejected: %v", address, err)
		}
	}
	settings["CARRIER_CONSIGNMENT_VERIFIER_KEYS_FILE"] = "/run/secrets/verifier-keys"
	if _, err := loadConfig(lookup); err == nil {
		t.Fatal("callback listener accepted verifier settings")
	}
	delete(settings, "CARRIER_CONSIGNMENT_VERIFIER_KEYS_FILE")
	for _, address := range []string{":8095", "0.0.0.0:8095", "[::]:8095", "localhost:8095"} {
		settings["HTTP_ADDRESS"] = address
		if _, err := loadConfig(lookup); err == nil {
			t.Fatalf("unsafe listener address %q was accepted", address)
		}
	}
}
