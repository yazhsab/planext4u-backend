package main

import "testing"

func TestFranchisePayoutConfigurationIsOptionalAndFailsClosed(t *testing.T) {
	lookup := func(values map[string]string) func(string) (string, bool) {
		return func(key string) (string, bool) { v, ok := values[key]; return v, ok }
	}
	c, err := loadFranchisePayoutConfig(lookup(nil), false)
	if err != nil || c.url != nil {
		t.Fatal(err)
	}
	if p, e := c.provider(); e != nil || p != nil {
		t.Fatal("missing provider must not imply a configured transfer", e)
	}
	for _, values := range []map[string]string{
		{"FRANCHISE_PAYOUT_TOKEN_FILE": "token"},
		{"FRANCHISE_PAYOUT_PROVIDER_URL": "https://payout.example.test"},
		{"FRANCHISE_PAYOUT_PROVIDER_URL": "http://remote.example.test", "FRANCHISE_PAYOUT_TOKEN_FILE": "token", "FRANCHISE_PAYOUT_HMAC_KEY_FILE": "key"},
		{"FRANCHISE_PAYOUT_PROVIDER_URL": "https://user:password@payout.example.test", "FRANCHISE_PAYOUT_TOKEN_FILE": "token", "FRANCHISE_PAYOUT_HMAC_KEY_FILE": "key"},
		{"FRANCHISE_PAYOUT_TIMEOUT": "0s"},
		{"FRANCHISE_PAYOUT_POLL_INTERVAL": "1h"},
	} {
		if _, err := loadFranchisePayoutConfig(lookup(values), true); err == nil {
			t.Fatal("unsafe or partial provider configuration accepted")
		}
	}
	local := map[string]string{"FRANCHISE_PAYOUT_PROVIDER_URL": "http://127.0.0.1:18082", "FRANCHISE_PAYOUT_TOKEN_FILE": "token", "FRANCHISE_PAYOUT_HMAC_KEY_FILE": "key"}
	if _, err := loadFranchisePayoutConfig(lookup(local), false); err == nil {
		t.Fatal("production plaintext transfer endpoint accepted")
	}
	if _, err := loadFranchisePayoutConfig(lookup(local), true); err != nil {
		t.Fatal(err)
	}
}
