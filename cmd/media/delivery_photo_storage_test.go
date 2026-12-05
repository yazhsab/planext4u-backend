package main

import (
	"strings"
	"testing"
)

func TestDeliveryPhotoRuntimeConfigRequiresExplicitIndiaNamespaces(t *testing.T) {
	base := map[string]string{
		"STORAGE_ENABLED": "true", "TENANT_ID": "11111111-1111-4111-8111-111111111111", "NAMESPACE_ID": "22222222-2222-4222-8222-222222222222", "COUNTRY": "IN",
		"AWS_PARTITION": "aws", "AWS_ACCOUNT_ID": "123456789012", "AWS_REGION": "ap-south-1", "ORIGINAL_BUCKET": "p4u-photo-original", "PROCESSED_BUCKET": "p4u-photo-processed",
		"UPLOAD_ROLE_ARN": "arn:aws:iam::123456789012:role/photo-upload", "PROCESSOR_ROLE_ARN": "arn:aws:iam::123456789012:role/photo-process", "ERASURE_ROLE_ARN": "arn:aws:iam::123456789012:role/photo-erase",
		"SCANNER_URL": "https://scanner.example.test/bytes", "PROCESSOR_URL": "https://processor.example.test/photo", "SCANNER_TOKEN_FILE": "/private/scanner-token", "PROCESSOR_TOKEN_FILE": "/private/processor-token",
	}
	lookup := func(values map[string]string) func(string) (string, bool) {
		return func(name string) (string, bool) {
			value, ok := values[strings.TrimPrefix(name, "MEDIA_DELIVERY_PHOTO_")]
			return value, ok
		}
	}
	if _, err := deliveryPhotoStorageConfig(lookup(base), "legacy-media"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"COUNTRY", "NAMESPACE_ID", "ORIGINAL_BUCKET", "PROCESSED_BUCKET", "PROCESSOR_ROLE_ARN", "SCANNER_URL", "PROCESSOR_URL", "SCANNER_TOKEN_FILE", "PROCESSOR_TOKEN_FILE"} {
		t.Run(key, func(t *testing.T) {
			copy := map[string]string{}
			for k, v := range base {
				copy[k] = v
			}
			delete(copy, key)
			if _, err := deliveryPhotoStorageConfig(lookup(copy), "legacy-media"); err == nil {
				t.Fatal("incomplete storage config accepted")
			}
		})
	}
	for _, change := range []map[string]string{{"COUNTRY": "NG"}, {"COUNTRY": "US"}, {"STORAGE_ENABLED": "yes"}, {"ORIGINAL_BUCKET": "legacy-media"}, {"PROCESSED_BUCKET": "p4u-photo-original"}, {"PROCESSOR_ROLE_ARN": base["UPLOAD_ROLE_ARN"]}, {"SCANNER_URL": "http://scanner.example.test/bytes"}, {"PROCESSOR_TOKEN_FILE": base["SCANNER_TOKEN_FILE"]}} {
		copy := map[string]string{}
		for k, v := range base {
			copy[k] = v
		}
		for k, v := range change {
			copy[k] = v
		}
		if _, err := deliveryPhotoStorageConfig(lookup(copy), "legacy-media"); err == nil {
			t.Fatal("unsafe or foreign-market config accepted", change)
		}
	}
	if cfg, err := deliveryPhotoStorageConfig(lookup(map[string]string{}), "legacy-media"); err != nil || cfg.scannerURL != nil {
		t.Fatal("photo storage was implicitly enabled")
	}
}
