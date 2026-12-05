package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	platformconfig "github.com/yazhsab/planext4u-backend/internal/platform/config"
)

func TestTransactionRuntimeConfigurationFailsClosed(t *testing.T) {
	t.Parallel()
	values := map[string]string{
		"APP_ENV":                          "production",
		"DATABASE_URL":                     "postgres://transaction:secret@database.example/p4u?sslmode=verify-full",
		"TENANT_ID":                        "afc1e0db-73cf-40b3-9927-33590133da0b",
		"SUPPORTED_COUNTRIES":              "IN",
		"WALLET_PROGRAM_FILE":              "/run/config/wallet-program.json",
		"BOOKING_OTP_KEY_FILE":             "/run/secrets/booking-otp-key",
		"EMERGENCY_DATA_KEY_FILE":          "/run/secrets/emergency-data-key",
		"LOCAL_VERTICALS_CONTACT_KEY_FILE": "/run/secrets/local-contact-key",
		"RAZORPAY_KEY_ID":                  "rzp_live_publickey0001",
		"RAZORPAY_API_SECRET_FILE":         "/run/secrets/razorpay-api",
		"RAZORPAY_WEBHOOK_SECRET_FILE":     "/run/secrets/razorpay-webhook",
		"NOTIFICATION_BASE_URL":            "https://notification.internal.example",
		"MEDIA_BASE_URL":                   "https://media.internal.example",
		"ORDER_NOTIFICATION_HMAC_KEY_FILE": "/run/secrets/order-notification",
	}
	lookup := func(key string) (string, bool) { value, ok := values[key]; return value, ok }
	config, err := loadRuntimeConfig(lookup)
	if err != nil || config.service.ServiceName != "planext4u-transaction" || config.service.HTTPAddress != ":8086" {
		t.Fatalf("config=%#v err=%v", config, err)
	}
	if !config.exactRiderDutyRequired {
		t.Fatal("production must require exact rider duties by default")
	}
	values["APP_ENV"] = "staging"
	if _, err := loadRuntimeConfig(lookup); err == nil || !strings.Contains(err.Error(), "staging Razorpay") {
		t.Fatalf("staging live key error = %v", err)
	}
	values["RAZORPAY_ALLOW_LIVE_STAGING"] = "true"
	if _, err := loadRuntimeConfig(lookup); err != nil {
		t.Fatalf("explicit live staging configuration rejected: %v", err)
	}
	values["RAZORPAY_BASE_URL"] = "https://unexpected.example"
	if _, err := loadRuntimeConfig(lookup); err == nil {
		t.Fatal("live staging accepted an alternate provider origin")
	}
	delete(values, "RAZORPAY_BASE_URL")
	values["RAZORPAY_ALLOW_LIVE_STAGING"] = "1"
	if _, err := loadRuntimeConfig(lookup); err == nil {
		t.Fatal("ambiguous live staging authorization accepted")
	}
	delete(values, "RAZORPAY_ALLOW_LIVE_STAGING")
	values["RAZORPAY_KEY_ID"] = "rzp_test_publickey0001"
	values["RAZORPAY_BASE_URL"] = "https://unexpected.example"
	if _, err := loadRuntimeConfig(lookup); err == nil || !strings.Contains(err.Error(), "staging Razorpay") {
		t.Fatalf("staging unapproved Razorpay endpoint error = %v", err)
	}
	values["RAZORPAY_BASE_URL"] = "https://api.razorpay.com"
	if _, err := loadRuntimeConfig(lookup); err != nil {
		t.Fatalf("staging rejected the Razorpay test configuration: %v", err)
	}
	delete(values, "RAZORPAY_BASE_URL")
	values["APP_ENV"] = "production"
	values["RAZORPAY_KEY_ID"] = "rzp_live_publickey0001"
	values["FULFILLMENT_EXACT_DUTY_REQUIRED"] = "false"
	if config, err := loadRuntimeConfig(lookup); err != nil || config.exactRiderDutyRequired {
		t.Fatalf("explicit rider duty rollout compatibility = %v, error = %v", config.exactRiderDutyRequired, err)
	}
	values["FULFILLMENT_EXACT_DUTY_REQUIRED"] = "1"
	if _, err := loadRuntimeConfig(lookup); err == nil || !strings.Contains(err.Error(), "FULFILLMENT_EXACT_DUTY_REQUIRED") {
		t.Fatalf("invalid rider duty setting error = %v", err)
	}
	delete(values, "FULFILLMENT_EXACT_DUTY_REQUIRED")
	for _, provider := range []struct {
		name     string
		settings map[string]string
	}{
		{"cash refund", map[string]string{"CASH_REFUND_PROVIDER_URL": "https://cash.internal.example", "CASH_REFUND_PROVIDER_TOKEN_FILE": "/run/secrets/cash-token", "CASH_REFUND_WEBHOOK_KEY_FILE": "/run/secrets/cash-callback"}},
		{"valuation", map[string]string{"MARKETPLACE_VALUATION_PROVIDER_URL": "https://valuation.internal.example", "MARKETPLACE_VALUATION_PROVIDER_TOKEN_FILE": "/run/secrets/valuation-token"}},
		{"owner verification", map[string]string{"OWNER_VERIFICATION_PROVIDER_URL": "https://identity.internal.example", "OWNER_VERIFICATION_PROVIDER_TOKEN_FILE": "/run/secrets/owner-token", "OWNER_VERIFICATION_RETURN_URL": "https://app.example/owner/return", "OWNER_VERIFICATION_HOSTED_HOSTS": "identity.provider.example"}},
		{"listing plans", map[string]string{"MARKETPLACE_PLAN_PROVIDER_URL": "https://plans.internal.example", "MARKETPLACE_PLAN_PROVIDER_TOKEN_FILE": "/run/secrets/plan-token", "MARKETPLACE_PLAN_HOSTED_HOSTS": "checkout.provider.example"}},
	} {
		for missing := range provider.settings {
			candidate := map[string]string{}
			for key, value := range values {
				candidate[key] = value
			}
			for key, value := range provider.settings {
				if key != missing {
					candidate[key] = value
				}
			}
			if _, err := loadRuntimeConfig(func(key string) (string, bool) { value, ok := candidate[key]; return value, ok }); err == nil {
				t.Errorf("%s accepted missing %s", provider.name, missing)
			}
		}
		for key, value := range provider.settings {
			values[key] = value
		}
		if _, err := loadRuntimeConfig(lookup); err != nil {
			t.Fatalf("%s rejected complete settings: %v", provider.name, err)
		}
		for key := range provider.settings {
			delete(values, key)
		}
	}
	values["SOCIAL_CALL_RELAY_KEY_FILE"] = "/run/secrets/call-relay"
	if _, err := loadRuntimeConfig(lookup); err == nil {
		t.Fatal("partial calling configuration accepted")
	}
	values["SOCIAL_ICE_PROVIDER_URL"] = "https://ice-provider.internal.example"
	values["SOCIAL_ICE_PROVIDER_TOKEN_FILE"] = "/run/secrets/ice-provider"
	if _, err := loadRuntimeConfig(lookup); err != nil {
		t.Fatalf("complete calling configuration rejected: %v", err)
	}
	values["SOCIAL_ICE_PROVIDER_URL"] = "http://ice-provider.internal"
	if _, err := loadRuntimeConfig(lookup); err == nil {
		t.Fatal("non-TLS production ICE provider accepted")
	}
	delete(values, "SOCIAL_CALL_RELAY_KEY_FILE")
	delete(values, "SOCIAL_ICE_PROVIDER_URL")
	delete(values, "SOCIAL_ICE_PROVIDER_TOKEN_FILE")
	delete(values, "MEDIA_BASE_URL")
	if _, err := loadRuntimeConfig(lookup); err == nil || !strings.Contains(err.Error(), "MEDIA_BASE_URL") {
		t.Fatalf("missing media authority: %v", err)
	}
	values["MEDIA_BASE_URL"] = "https://media.internal.example"
	delete(values, "RAZORPAY_WEBHOOK_SECRET_FILE")
	if _, err := loadRuntimeConfig(lookup); err == nil || !strings.Contains(err.Error(), "RAZORPAY") {
		t.Fatalf("incomplete provider error=%v", err)
	}
}

func TestRiderDutyTelemetryDoesNotExposeSessionIdentifiers(t *testing.T) {
	for _, operation := range []string{"end", "location"} {
		request := httptest.NewRequest(http.MethodPost, "/v1/rider/duties/2fc489fa-5b3e-4055-8494-a62150a5864a/"+operation, nil)
		if route := transactionRoute(request); route != "/v1/rider/duties/{duty_id}/"+operation {
			t.Errorf("route template = %s", route)
		}
	}
}

func TestHostedBridgeRejectsUnsafeDestinations(t *testing.T) {
	t.Parallel()
	for _, change := range []struct{ key, value string }{
		{"OWNER_VERIFICATION_PROVIDER_URL", "http://identity.internal"},
		{"OWNER_VERIFICATION_PROVIDER_URL", "https://user:secret@identity.example"},
		{"OWNER_VERIFICATION_RETURN_URL", "http://app.example/return"},
		{"OWNER_VERIFICATION_RETURN_URL", "https://app.example/return#token"},
		{"OWNER_VERIFICATION_HOSTED_HOSTS", "https://identity.example"},
		{"OWNER_VERIFICATION_HOSTED_HOSTS", "identity.example:443"},
		{"OWNER_VERIFICATION_HOSTED_HOSTS", "identity.example/path"},
	} {
		values := map[string]string{"OWNER_VERIFICATION_PROVIDER_URL": "https://identity.internal.example", "OWNER_VERIFICATION_PROVIDER_TOKEN_FILE": "/run/secrets/owner-token", "OWNER_VERIFICATION_RETURN_URL": "https://app.example/return", "OWNER_VERIFICATION_HOSTED_HOSTS": "identity.provider.example"}
		values[change.key] = change.value
		if _, err := loadHostedBridge(func(key string) (string, bool) { value, ok := values[key]; return value, ok }, "OWNER_VERIFICATION", true, platformconfig.EnvironmentProduction); err == nil {
			t.Errorf("accepted %s=%s", change.key, change.value)
		}
	}
}

func TestTransactionDatabaseRequiresVerifiedTLSOutsideDevelopment(t *testing.T) {
	t.Parallel()
	runtime := runtimeConfig{service: platformconfig.Config{Environment: platformconfig.EnvironmentProduction}, databaseMaxConns: 10, databaseMinConns: 1, databaseMaxLifetime: 30 * time.Minute}
	if _, err := databaseConfig("postgres://transaction:secret@database.example/p4u?sslmode=require", runtime); err == nil || !strings.Contains(err.Error(), "verify-full") {
		t.Fatalf("TLS validation error=%v", err)
	}
}

func TestTransactionServiceURLAllowsOnlyPrivateHTTPOutsideDevelopment(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"http://notification:8089", "http://notification.production.planext4u.internal:8089"} {
		if _, err := parseServiceURL(raw, platformconfig.EnvironmentProduction); err != nil {
			t.Fatalf("private service URL %q rejected: %v", raw, err)
		}
	}
	for _, raw := range []string{"http://notification.example.com", "http://127.0.0.1:8089", "http://user:secret@notification"} {
		if _, err := parseServiceURL(raw, platformconfig.EnvironmentProduction); err == nil {
			t.Fatalf("public or credentialed HTTP service URL %q accepted", raw)
		}
	}
}

func TestWalletProgramUsesExplicitDurations(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "wallet.json")
	contents := `{"referral_base_url":"https://planext4u.example/referral","refill_offers":[{"id":"refill-100","country":"IN","points":100,"bonus_points":10,"price":{"amount_minor":10000,"currency":"INR"},"payment_methods":["RAZORPAY"],"expires_after":"8760h"}],"campaigns":[]}`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	program, err := loadWalletProgram(path)
	if err != nil || len(program.RefillOffers) != 1 || program.RefillOffers[0].ExpiresAfter != 365*24*time.Hour {
		t.Fatalf("program=%#v err=%v", program, err)
	}
}
