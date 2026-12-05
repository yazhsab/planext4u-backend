package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestNotificationPreferenceErasureRequiresExplicitEnabledRegistry(t *testing.T) {
	for _, tc := range []struct {
		value                      string
		registry, enabled, invalid bool
	}{
		{"", true, false, false}, {"false", true, false, false},
		{"true", false, false, true}, {"true", true, true, false}, {"1", true, false, true},
	} {
		lookup := func(key string) (string, bool) {
			if key != "DATA_ERASURE_NOTIFICATION_PREFERENCES_ENABLED" {
				t.Fatalf("unexpected flag lookup: %s", key)
			}
			return tc.value, true
		}
		got, err := notificationPreferenceErasureEnabled(lookup, tc.registry)
		if got != tc.enabled || (err != nil) != tc.invalid {
			t.Fatalf("incorrect gate for %q / registry %v: %v, %v", tc.value, tc.registry, got, err)
		}
	}
}

func TestPhotoRestoreRecoveryRequiresExplicitPrivateMediaGate(t *testing.T) {
	const flag = "DATA_ERASURE_BOUND_DELIVERY_PHOTO_RESTORE_RECOVERY_ENABLED"
	for _, tc := range []struct {
		name, value      string
		present, parent  bool
		enabled, invalid bool
	}{
		{"unset", "", false, false, false, false},
		{"unset with parent", "", false, true, false, false},
		{"paused", "false", true, true, false, false},
		{"explicit", "true", true, true, true, false},
		{"missing parent", "true", true, false, false, true},
		{"numeric", "1", true, true, false, true},
		{"uppercase", "TRUE", true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(key string) (string, bool) {
				if key != flag {
					t.Fatalf("unexpected flag lookup: %s", key)
				}
				return tc.value, tc.present
			}
			got, err := erasureActionEnabled(lookup, tc.parent, flag)
			if got != tc.enabled || (err != nil) != tc.invalid {
				t.Fatalf("got enabled=%t err=%v; want enabled=%t invalid=%t", got, err, tc.enabled, tc.invalid)
			}
		})
	}
}

func TestConfigureMediaErasureAssessmentRequiresEnabledRegistryAndIndependentProof(t *testing.T) {
	settings := map[string]string{}
	lookup := func(k string) (string, bool) { v, ok := settings[k]; return v, ok }
	if client, err := configureMediaErasureAssessment(lookup, false, false); client != nil || err != nil {
		t.Fatal("unset owner must be disabled", err)
	}
	settings["MEDIA_ERASURE_ASSESSMENT_BASE_URL"] = "https://media.example.test"
	if client, err := configureMediaErasureAssessment(lookup, true, false); client != nil || err == nil {
		t.Fatal("partial configuration must fail")
	}
	dir := t.TempDir()
	media, identity := filepath.Join(dir, "media.key"), filepath.Join(dir, "identity.key")
	key := bytes.Repeat([]byte{0xa2}, 32)
	if err := os.WriteFile(media, key, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(identity, append(key, 0), 0600); err != nil {
		t.Fatal(err)
	}
	settings["MEDIA_ERASURE_ASSESSMENT_HMAC_KEY_FILE"] = media
	settings["IDENTITY_ERASURE_ASSESSMENT_HMAC_KEY_FILE"] = identity
	if client, err := configureMediaErasureAssessment(lookup, false, false); client != nil || err == nil {
		t.Fatal("a disabled registry must reject owner settings")
	}
	if client, err := configureMediaErasureAssessment(lookup, true, false); client != nil || err == nil {
		t.Fatal("identity and media must not share effective HMAC key material")
	}
	if err := os.WriteFile(identity, bytes.Repeat([]byte{0xe4}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if client, err := configureMediaErasureAssessment(lookup, true, false); client == nil || err != nil {
		t.Fatal("valid independent source configuration was rejected", err)
	} else {
		client.CloseIdleConnections()
	}
}
