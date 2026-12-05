package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
)

const (
	advertisingCashFlag         = "ADVERTISING_CASH_RECONCILIATION_ENABLED"
	advertisingCashScopeJSON    = "ADVERTISING_CASH_SCOPES_JSON"
	advertisingCashRemitURL     = "ADVERTISING_CASH_REMITTANCE_BASE_URL"
	advertisingCashRemitKeyFile = "ADVERTISING_CASH_REMITTANCE_HMAC_KEY_FILE"
	advertisingCashBankKeyFile  = "ADVERTISING_CASH_BANK_HMAC_KEY_FILE"
	advertisingCashTestTenant   = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	advertisingCashOtherTenant  = "11111111-2222-4333-8444-555555555555"
)

type advertisingCashEnv map[string]string

func (env advertisingCashEnv) lookup(key string) (string, bool) {
	value, ok := env[key]
	return value, ok
}

func advertisingCashTestScope() adcashevidence.Scope {
	return adcashevidence.Scope{
		TenantID: advertisingCashTestTenant, CountryCode: "IN", Provider: "ADMOB",
		PublisherID: "pub-test-india", SettlementAccountID: "settlement-india",
	}
}

func advertisingCashTestBindings(t *testing.T, scopes ...adcashevidence.Scope) string {
	t.Helper()
	raw, err := json.Marshal(scopes)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func advertisingCashTestEnvironment(t *testing.T) advertisingCashEnv {
	t.Helper()
	dir := t.TempDir()
	remitKey := filepath.Join(dir, "remittance.key")
	bankKey := filepath.Join(dir, "bank.key")
	if err := os.WriteFile(remitKey, bytes.Repeat([]byte{0xA1}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bankKey, bytes.Repeat([]byte{0xB2}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	return advertisingCashEnv{
		advertisingCashFlag:                        "true",
		advertisingCashRemitURL:                    "https://publisher-remittances.example.test",
		"ADVERTISING_CASH_REMITTANCE_AUTHORITY_ID": "publisher-remittances",
		advertisingCashRemitKeyFile:                remitKey,
		"ADVERTISING_CASH_BANK_BASE_URL":           "https://bank-credits.example.test",
		"ADVERTISING_CASH_BANK_AUTHORITY_ID":       "bank-credits",
		advertisingCashBankKeyFile:                 bankKey,
		advertisingCashScopeJSON:                   advertisingCashTestBindings(t, advertisingCashTestScope()),
	}
}

func TestAdvertisingCashConfigurationDefaultsDisabledAndRejectsPartialSetup(t *testing.T) {
	for _, env := range []advertisingCashEnv{nil, {advertisingCashFlag: "false"}} {
		client, scopes, err := configureAdvertisingCash(env.lookup, false)
		if client != nil || scopes != nil || err != nil {
			t.Fatalf("default advertising cash must be disabled, client %v, scopes configured %v, error %v", client != nil, scopes != nil, err)
		}
	}
	for _, env := range []advertisingCashEnv{
		{advertisingCashFlag: "true"},
		{advertisingCashFlag: "yes"},
		{advertisingCashRemitURL: "https://publisher-remittances.example.test"},
		{advertisingCashFlag: "false", advertisingCashRemitURL: "https://publisher-remittances.example.test"},
	} {
		client, scopes, err := configureAdvertisingCash(env.lookup, false)
		if client != nil || scopes != nil || err == nil {
			t.Fatal("partial or invalid advertising cash configuration was accepted")
		}
	}
}

func TestAdvertisingCashConfiguredBindingsRequireExactTenantAndCountry(t *testing.T) {
	env := advertisingCashTestEnvironment(t)
	india := advertisingCashTestScope()
	uk := india
	uk.CountryCode, uk.PublisherID, uk.SettlementAccountID = "GB", "pub-test-uk", "settlement-uk"
	env[advertisingCashScopeJSON] = advertisingCashTestBindings(t, india, uk)
	client, scopes, err := configureAdvertisingCash(env.lookup, false)
	if client == nil || scopes == nil || err != nil {
		t.Fatalf("valid independent HTTPS configuration failed, error %v", err)
	}
	defer client.CloseIdleConnections()
	for _, scope := range []adcashevidence.Scope{india, uk} {
		binding, ok := scopes(scope.TenantID, scope.CountryCode)
		if !ok || binding.Scope != scope || binding.RemittanceAuthorityID != "publisher-remittances" || binding.BankAuthorityID != "bank-credits" {
			t.Fatalf("incorrect binding for %s, got %+v", scope.CountryCode, binding)
		}
	}
	for _, key := range [][2]string{{india.TenantID, "US"}, {india.TenantID, "in"}, {strings.ToUpper(india.TenantID), "IN"}, {advertisingCashOtherTenant, "IN"}} {
		if _, ok := scopes(key[0], key[1]); ok {
			t.Fatalf("unconfigured tenant and country resolved to a binding, key %v", key)
		}
	}
}

func TestAdvertisingCashRejectsMalformedOrDuplicateBindings(t *testing.T) {
	scope := advertisingCashTestScope()
	valid := advertisingCashTestBindings(t, scope)
	duplicateScope := scope
	duplicateScope.SettlementAccountID = "different-account"
	reusedAccount := scope
	reusedAccount.TenantID, reusedAccount.CountryCode = advertisingCashOtherTenant, "GB"
	for _, test := range []struct{ name, input string }{
		{"empty", "[]"},
		{"null", "null"},
		{"trailing JSON", valid + "[]"},
		{"unknown field", strings.Replace(valid, "settlement_account_id", "bank_account_number", 1)},
		{"invalid alias", strings.Replace(valid, scope.SettlementAccountID, "settlement/alias", 1)},
		{"invalid country", strings.Replace(valid, scope.CountryCode, "in", 1)},
		{"noncanonical tenant", strings.Replace(valid, scope.TenantID, strings.ToUpper(scope.TenantID), 1)},
		{"duplicate scope", advertisingCashTestBindings(t, scope, duplicateScope)},
		{"reused account in different scope", advertisingCashTestBindings(t, scope, reusedAccount)},
		{"oversized configuration", strings.Repeat(" ", 64*1024) + valid},
	} {
		t.Run(test.name, func(t *testing.T) {
			if scopes, err := parseAdvertisingCashScopes(test.input, "publisher-remittances", "bank-credits"); scopes != nil || err == nil {
				t.Fatal("invalid scope bindings accepted")
			}
		})
	}
}

func TestAdvertisingCashRequiresSeparateProtectedKeyMaterial(t *testing.T) {
	env := advertisingCashTestEnvironment(t)
	bankKey := env[advertisingCashBankKeyFile]
	if err := os.WriteFile(bankKey, bytes.Repeat([]byte{0xA1}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	client, scopes, err := configureAdvertisingCash(env.lookup, false)
	if client != nil || scopes != nil || err == nil {
		t.Fatal("duplicate key material in separate files accepted")
	}
	if err := os.WriteFile(bankKey, bytes.Repeat([]byte{0xB2}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bankKey, 0644); err != nil {
		t.Fatal(err)
	}
	client, scopes, err = configureAdvertisingCash(env.lookup, false)
	if client != nil || scopes != nil || err == nil {
		t.Fatal("group-readable key accepted")
	}
}

func TestAdvertisingCashPlaintextLoopbackIsDevelopmentOnly(t *testing.T) {
	env := advertisingCashTestEnvironment(t)
	env[advertisingCashRemitURL] = "http://127.0.0.1:17891"
	client, scopes, err := configureAdvertisingCash(env.lookup, false)
	if client != nil || scopes != nil || err == nil {
		t.Fatal("plaintext evidence authority accepted outside development")
	}
	client, scopes, err = configureAdvertisingCash(env.lookup, true)
	if client == nil || scopes == nil || err != nil {
		t.Fatalf("loopback evidence authority rejected in development, error %v", err)
	}
	defer client.CloseIdleConnections()
	env[advertisingCashRemitURL] = "http://publisher-remittances.example.test"
	remote, remoteScopes, err := configureAdvertisingCash(env.lookup, true)
	if remote != nil || remoteScopes != nil || err == nil {
		t.Fatal("non-loopback plaintext evidence authority accepted in development")
	}
}
