package main

import "testing"

func TestEmailRuntimeSelectsProviderAndFailsClosed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, provider string
		values         map[string]string
		valid          bool
	}{
		{name: "disabled", valid: true},
		{name: "shared Firebase Auth alone", valid: true},
		{name: "legacy SES", provider: "ses", valid: true, values: map[string]string{"SES_FROM_EMAIL": "orders@example.invalid", "SES_REGION": "ap-south-1"}},
		{name: "Resend", provider: "resend", valid: true, values: map[string]string{"EMAIL_PROVIDER": "resend", "RESEND_FROM_EMAIL": "orders@example.invalid", "RESEND_API_KEY_FILE": "/run/secrets/resend"}},
		{name: "inferred Resend", provider: "resend", valid: true, values: map[string]string{"RESEND_FROM_EMAIL": "orders@example.invalid", "RESEND_API_KEY_FILE": "/run/secrets/resend"}},
		{name: "missing key file", values: map[string]string{"EMAIL_PROVIDER": "resend", "RESEND_FROM_EMAIL": "orders@example.invalid"}},
		{name: "relative key file", values: map[string]string{"RESEND_FROM_EMAIL": "orders@example.invalid", "RESEND_API_KEY_FILE": "resend-key"}},
		{name: "missing sender", values: map[string]string{"RESEND_API_KEY_FILE": "/run/secrets/resend"}},
		{name: "mixed providers", values: map[string]string{"RESEND_FROM_EMAIL": "orders@example.invalid", "RESEND_API_KEY_FILE": "/run/secrets/resend", "SES_FROM_EMAIL": "orders@example.invalid", "SES_REGION": "ap-south-1"}},
		{name: "unsupported provider", values: map[string]string{"EMAIL_PROVIDER": "unknown"}},
		{name: "missing contactability", values: map[string]string{"RESEND_FROM_EMAIL": "orders@example.invalid", "RESEND_API_KEY_FILE": "/run/secrets/resend", "NOTIFICATION_CONTACTABILITY_ENABLED": "false"}},
		{name: "emulated Firebase", values: map[string]string{"RESEND_FROM_EMAIL": "orders@example.invalid", "RESEND_API_KEY_FILE": "/run/secrets/resend", "FIREBASE_AUTH_EMULATOR_HOST": "localhost:9099"}},
		{name: "relative auth file", values: map[string]string{"RESEND_FROM_EMAIL": "orders@example.invalid", "RESEND_API_KEY_FILE": "/run/secrets/resend", "FIREBASE_AUTH_SERVICE_ACCOUNT_FILE": "firebase.json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{}
			if tc.name != "disabled" {
				values = map[string]string{"FIREBASE_AUTH_PROJECT_ID": "planext4u-staging", "FIREBASE_AUTH_SERVICE_ACCOUNT_FILE": "/run/secrets/firebase.json", "NOTIFICATION_CONTACTABILITY_ENABLED": "true"}
			}
			for key, value := range tc.values {
				values[key] = value
			}
			lookup := func(key string) (string, bool) { value, ok := values[key]; return value, ok }
			config, err := loadEmailRuntime(lookup)
			if (err == nil) != tc.valid || (tc.valid && config.provider != tc.provider) {
				t.Fatalf("provider=%q valid=%v error=%v", config.provider, tc.valid, err)
			}
		})
	}
}
