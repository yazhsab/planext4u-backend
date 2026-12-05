package main

import (
	"net/http/httptest"
	"testing"
)

func TestPaymentRecoveryKeyIsAnOptionalIndependentRuntimeCapability(t *testing.T) {
	values := map[string]string{"NOTIFICATION_BASE_URL": "https://notification.internal.example", "MEDIA_BASE_URL": "https://media.internal.example", "ORDER_NOTIFICATION_HMAC_KEY_FILE": "/run/secrets/order-notification", "RAZORPAY_KEY_ID": "rzp_live_publickey0001", "RAZORPAY_API_SECRET_FILE": "/run/secrets/razorpay-api", "RAZORPAY_WEBHOOK_SECRET_FILE": "/run/secrets/razorpay-webhook", "APP_ENV": "production", "DATABASE_URL": "postgres://transaction:secret@database.example/p4u?sslmode=verify-full", "TENANT_ID": "afc1e0db-73cf-40b3-9927-33590133da0b", "WALLET_PROGRAM_FILE": "/run/config/wallet.json", "BOOKING_OTP_KEY_FILE": "/run/secrets/otp", "EMERGENCY_DATA_KEY_FILE": "/run/secrets/emergency", "LOCAL_VERTICALS_CONTACT_KEY_FILE": "/run/secrets/contact"}
	lookup := func(k string) (string, bool) { v, ok := values[k]; return v, ok }
	runtime, e := loadRuntimeConfig(lookup)
	if e != nil || runtime.paymentRecoveryCursorKeyFile != "" {
		t.Fatal("recovery key became a provider/legacy requirement", e)
	}
	values["PAYMENT_RECOVERY_CURSOR_KEY_FILE"] = "/run/secrets/payment-recovery-cursor"
	runtime, e = loadRuntimeConfig(lookup)
	if e != nil || runtime.paymentRecoveryCursorKeyFile != values["PAYMENT_RECOVERY_CURSOR_KEY_FILE"] {
		t.Fatal("explicit recovery key setting lost", e)
	}
	if got := transactionRoute(httptest.NewRequest("GET", "/v1/payments/recovery?limit=1&cursor=opaque", nil)); got != "/v1/payments/recovery" {
		t.Fatal("recovery metric treated as a raw payment ID", got)
	}
}
