package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/media"
)

func TestMediaErasureAssessmentStartupDefaultsOffAndRequiresExactBindings(t *testing.T) {
	const (
		flag      = "MEDIA_ERASURE_ASSESSMENT_ENABLED"
		key       = "MEDIA_ERASURE_ASSESSMENT_HMAC_KEY_FILE"
		scopes    = "MEDIA_ERASURE_ASSESSMENT_SCOPES_JSON"
		versions  = "MEDIA_ERASURE_ASSESSMENT_VERSIONS_ENABLED"
		namespace = "MEDIA_ERASURE_ASSESSMENT_OBSERVE_VERSION_NAMESPACE"
	)
	lookup := func(env map[string]string) func(string) (string, bool) {
		return func(name string) (string, bool) { value, ok := env[name]; return value, ok }
	}
	for _, env := range []map[string]string{nil, {flag: "false"}, {versions: "false"}, {namespace: "false"}} {
		if runtime, err := configureMediaErasureAssessment(t.Context(), nil, nil, lookup(env)); err != nil || runtime != nil {
			t.Fatalf("default enabled media erasure assessment, error %v", err)
		}
	}
	file := filepath.Join(t.TempDir(), "media-assessment.key")
	if err := os.WriteFile(file, bytes.Repeat([]byte{0x81}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	const scope = `{"tenant_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","country":"IN"}`
	for _, env := range []map[string]string{
		{flag: "yes"},
		{flag: "false", key: file},
		{versions: "true"},
		{flag: "false", versions: "true"},
		{namespace: "true"},
		{flag: "false", namespace: "true"},
		{flag: "true", namespace: " true", key: file, scopes: "[" + scope + "]"},
		{flag: "true", versions: " true", key: file, scopes: "[" + scope + "]"},
		{flag: "true", key: file},
		{flag: "true", scopes: "[" + scope + "]"},
		{flag: "true", key: file, scopes: "[" + scope + "," + scope + "]"},
		{flag: "true", key: file, scopes: "[" + scope + "] {}"},
		{flag: "true", key: file, scopes: `[{"tenant_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","country":"GLOBAL"}]`},
		{flag: "true", key: file, scopes: `[{"tenant_id":"noncanonical","country":"IN"}]`},
	} {
		if runtime, err := configureMediaErasureAssessment(t.Context(), &media.PostgresRepository{}, nil, lookup(env)); err == nil || runtime != nil {
			t.Fatal("incomplete or invalid media erasure assessment configuration accepted")
		}
	}
}
