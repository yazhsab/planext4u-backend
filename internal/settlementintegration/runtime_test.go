package settlementintegration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func lookup(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) { v, ok := values[key]; return v, ok }
}
func TestProviderConfigurationMissingAndUnsafeInputsFailClosed(t *testing.T) {
	c, err := Load(lookup(nil), false)
	if err != nil {
		t.Fatal(err)
	}
	if p, e := c.Provider(); e != nil || p != nil {
		t.Fatal("missing provider implied outgoing authority", e)
	}
	base := map[string]string{"SETTLEMENT_PAYOUT_PROVIDER_URL": "https://payout.example.test", "SETTLEMENT_PAYOUT_TOKEN_FILE": "/missing-token", "SETTLEMENT_PAYOUT_HMAC_KEY_FILE": "/missing-key"}
	for _, tc := range []struct{ key, value string }{
		{"SETTLEMENT_PAYOUT_PROVIDER_URL", ""}, {"SETTLEMENT_PAYOUT_PROVIDER_URL", "http://payout.example.test"}, {"SETTLEMENT_PAYOUT_PROVIDER_URL", "https://user:secret@payout.example.test"}, {"SETTLEMENT_PAYOUT_PROVIDER_URL", "https://payout.example.test/api"}, {"SETTLEMENT_PAYOUT_PROVIDER_URL", "https://payout.example.test?"}, {"SETTLEMENT_PAYOUT_TOKEN_FILE", ""}, {"SETTLEMENT_PAYOUT_HMAC_KEY_FILE", ""}, {"SETTLEMENT_PAYOUT_TIMEOUT", "0s"}, {"SETTLEMENT_PAYOUT_POLL_INTERVAL", "2h"},
	} {
		v := map[string]string{}
		for k, s := range base {
			v[k] = s
		}
		v[tc.key] = tc.value
		if _, e := Load(lookup(v), false); e == nil {
			t.Fatalf("unsafe setting accepted %s", tc.key)
		}
	}
	base["SETTLEMENT_PAYOUT_PROVIDER_URL"] = "http://127.0.0.1:18082"
	if _, e := Load(lookup(base), false); e == nil {
		t.Fatal("production plaintext accepted")
	}
	c, err = Load(lookup(base), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := c.Provider(); e == nil {
		t.Fatal("missing credential files accepted")
	}
}

func TestProviderUsesBoundedFileCredentials(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	key := filepath.Join(dir, "hmac")
	if e := os.WriteFile(token, []byte("local-test-token"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(key, []byte(strings.Repeat("k", 64)), 0600); e != nil {
		t.Fatal(e)
	}
	c, e := Load(lookup(map[string]string{"SETTLEMENT_PAYOUT_PROVIDER_URL": "https://payout.example.test", "SETTLEMENT_PAYOUT_TOKEN_FILE": token, "SETTLEMENT_PAYOUT_HMAC_KEY_FILE": key}), false)
	if e != nil {
		t.Fatal(e)
	}
	if p, e := c.Provider(); e != nil || p == nil {
		t.Fatal("configured provider unavailable", e)
	}
	if e := os.WriteFile(key, []byte(strings.Repeat("k", 4097)), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e := c.Provider(); e == nil {
		t.Fatal("oversized credential accepted")
	}
}
