package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifierDefaultsOffAndAcceptsOnlyLoopbackPublicKeys(t *testing.T) {
	var output, diagnostic bytes.Buffer
	if code := run(context.Background(), nil, func(string) (string, bool) { return "", false }, &output, &diagnostic); code != 0 ||
		output.String() != "carrier consignment verifier disabled\n" || diagnostic.Len() != 0 {
		t.Fatalf("default-off command returned code %d", code)
	}
	dir := t.TempDir()
	values := map[string]string{
		"CARRIER_CONSIGNMENT_VERIFIER_ENABLED":           "true",
		"CARRIER_CONSIGNMENT_VERIFIER_DATABASE_URL_FILE": filepath.Join(dir, "database"),
		"CARRIER_CONSIGNMENT_VERIFIER_KEYS_FILE":         filepath.Join(dir, "keys"),
		"HTTP_ADDRESS":                                   "0.0.0.0:8096",
	}
	lookup := func(key string) (string, bool) { v, ok := values[key]; return v, ok }
	if _, err := loadConfig(lookup); err == nil {
		t.Fatal("wildcard listener accepted")
	}
	values["HTTP_ADDRESS"] = "127.0.0.1:8096"
	if _, err := loadConfig(lookup); err != nil {
		t.Fatal("loopback configuration rejected")
	}
	values["CARRIER_CALLBACK_ACCOUNTS_FILE"] = "/isolated/callback-only"
	if _, err := loadConfig(lookup); err == nil {
		t.Fatal("callback account settings were accepted in verifier runtime")
	}
	path := filepath.Join(dir, "keys")
	privateShape := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 64))
	if err := os.WriteFile(path, []byte(`[{"verification_key_base64":"`+privateShape+`"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPublicKeys(path); err == nil {
		t.Fatal("Ed25519 private key length accepted as pinned public key")
	}
	if err := os.WriteFile(path, []byte(`[{"signing_key_base64":"`+privateShape+`"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPublicKeys(path); err == nil {
		t.Fatal("private signing material accepted")
	}
}
