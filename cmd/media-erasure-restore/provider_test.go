//go:build linux || darwin

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func TestRestoreProviderConfigIsOfflineBoundAndDistinct(t *testing.T) {
	f := fixtureSource(t, false)
	pin := f.pin
	tenant, namespace := uuid.MustParse(pin.Scope.TenantID), uuid.MustParse(pin.Scope.NamespaceID)
	binding := media.SignatureOriginalBinding{
		TenantID: tenant, GenerationID: namespace, Country: pin.Scope.Country,
		Partition: "aws", Region: "ap-south-1", AccountID: "123456789012", Bucket: "p4u-synthetic-restore",
		KeyPrefix: "tenants/" + tenant.String() + "/owners/",
	}
	sha, err := binding.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	pin.Scope.NamespaceSHA256 = sha
	sealPath := filepath.Join(filepath.Dir(f.config.pinFile), "provider-seal")
	if err := os.WriteFile(sealPath, bytes.Repeat([]byte{5}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{
		"PROVIDER_ENABLED": "true", "PROVIDER_AWS_PARTITION": binding.Partition, "PROVIDER_AWS_ACCOUNT_ID": binding.AccountID,
		"PROVIDER_AWS_REGION": binding.Region, "PROVIDER_BUCKET": binding.Bucket,
		"PROVIDER_UPLOAD_ROLE_ARN":   "arn:aws:iam::123456789012:role/synthetic-upload",
		"PROVIDER_WORKER_ROLE_ARN":   "arn:aws:iam::123456789012:role/synthetic-worker",
		"PROVIDER_READ_ROLE_ARN":     "arn:aws:iam::123456789012:role/synthetic-restore-reader",
		"PROVIDER_BARRIER_SEAL_FILE": sealPath,
	}
	value := func(key string) string { return values[key] }
	provider, err := configureRestoreProvider(value, f.config, pin)
	if err != nil || provider == nil || provider.verifier != nil {
		t.Fatalf("provider config reached runtime or failed exact binding: %v", err)
	}
	defer provider.close()
	if _, _, err := provider.VerifySignatureOriginalRestore(t.Context(), mediaerasurejournal.Status{}); !errors.Is(err, errRestoreBlocked) ||
		provider.verifier != nil {
		t.Fatal("pending status caused provider initialization")
	}
	for label, mutate := range map[string]func(map[string]string){
		"wrong bucket":                func(v map[string]string) { v["PROVIDER_BUCKET"] = "p4u-synthetic-other" },
		"same role":                   func(v map[string]string) { v["PROVIDER_READ_ROLE_ARN"] = v["PROVIDER_WORKER_ROLE_ARN"] },
		"foreign role":                func(v map[string]string) { v["PROVIDER_READ_ROLE_ARN"] = "arn:aws:iam::123456789013:role/foreign" },
		"wrong key file":              func(v map[string]string) { v["PROVIDER_BARRIER_SEAL_FILE"] = f.config.journalKeyFile },
		"fence without recovery role": func(v map[string]string) { v["PROVIDER_RECOVERY_WRITERS_FENCED"] = "true" },
		"recovery role reused as reader": func(v map[string]string) {
			v["PROVIDER_RECOVERY_ROLE_ARN"] = v["PROVIDER_READ_ROLE_ARN"]
			v["PROVIDER_RECOVERY_WRITERS_FENCED"] = "true"
		},
	} {
		t.Run(label, func(t *testing.T) {
			cloned := make(map[string]string, len(values))
			for key, val := range values {
				cloned[key] = val
			}
			mutate(cloned)
			if configured, err := configureRestoreProvider(func(k string) string { return cloned[k] }, f.config, pin); !errors.Is(err, errRestoreBlocked) || configured != nil {
				t.Fatal("invalid provider configuration could reach owner reconciliation")
			}
		})
	}
	if configured, err := configureRestoreProvider(func(string) string { return "" }, f.config, pin); err != nil || configured != nil {
		t.Fatal("absent provider configuration is not disabled by default")
	}
	values["PROVIDER_RECOVERY_ROLE_ARN"] = "arn:aws:iam::123456789012:role/synthetic-recovery"
	values["PROVIDER_RECOVERY_WRITERS_FENCED"] = "true"
	if configured, err := configureRestoreProvider(value, f.config, pin); err != nil || configured == nil || configured.verifier != nil ||
		!configured.namespace.RecoveryWritersFenced || configured.namespace.RecoveryRoleARN != values["PROVIDER_RECOVERY_ROLE_ARN"] {
		t.Fatal("read-only operator did not accept the exact fenced configuration", err)
	} else {
		configured.close()
	}
	pin.Scope.NamespaceSHA256 = strings.Repeat("c", 64)
	if _, err := configureRestoreProvider(value, f.config, pin); !errors.Is(err, errRestoreBlocked) {
		t.Fatal("pin did not bind provider descriptor")
	}
}
