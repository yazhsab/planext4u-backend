package main

import "testing"

func TestProspectiveActivityPolicyRequiresExplicitStartupSelection(t *testing.T) {
	values := map[string]string{"APP_ENV": "production", "DATABASE_URL": "postgres://transaction:secret@database.example/p4u?sslmode=verify-full", "TENANT_ID": "afc1e0db-73cf-40b3-9927-33590133da0b", "WALLET_PROGRAM_FILE": "/run/config/wallet.json", "BOOKING_OTP_KEY_FILE": "/run/secrets/otp", "EMERGENCY_DATA_KEY_FILE": "/run/secrets/emergency", "LOCAL_VERTICALS_CONTACT_KEY_FILE": "/run/secrets/contact", "RAZORPAY_KEY_ID": "rzp_live_publickey0001", "RAZORPAY_API_SECRET_FILE": "/run/secrets/razorpay-api", "RAZORPAY_WEBHOOK_SECRET_FILE": "/run/secrets/razorpay-webhook", "NOTIFICATION_BASE_URL": "https://notification.internal.example", "MEDIA_BASE_URL": "https://media.internal.example", "ORDER_NOTIFICATION_HMAC_KEY_FILE": "/run/secrets/order-notification"}
	lookup := func(k string) (string, bool) { v, ok := values[k]; return v, ok }
	cfg, e := loadRuntimeConfig(lookup)
	if e != nil || cfg.newActivity {
		t.Fatal("unselected future policy activated", e)
	}
	values["PARTICIPANT_NEW_ACTIVITY_ENABLED"] = "true"
	cfg, e = loadRuntimeConfig(lookup)
	if e != nil || !cfg.newActivity {
		t.Fatal("trusted prospective policy selection lost", e)
	}
	values["PARTICIPANT_NEW_ACTIVITY_ENABLED"] = "false"
	cfg, e = loadRuntimeConfig(lookup)
	if e != nil || cfg.newActivity {
		t.Fatal("explicit lower-SQL compatibility lost", e)
	}
	values["PARTICIPANT_NEW_ACTIVITY_ENABLED"] = "1"
	if _, e = loadRuntimeConfig(lookup); e == nil {
		t.Fatal("ambiguous feature selection accepted")
	}
}
