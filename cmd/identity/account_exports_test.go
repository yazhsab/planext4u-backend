package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestAccountExportDisabledRuntimeDoesNotRequireNewSchemaOrRewriteSummary(t *testing.T) {
	r, e := configureAccountExports(context.Background(), nil, "development", func(string) (string, bool) { return "", false })
	if e != nil {
		t.Fatal(e)
	}
	defer r.close()
	if e = r.Ready(context.Background()); e != nil {
		t.Fatal(e)
	}
	h := r.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(201) }))
	legacy := httptest.NewRecorder()
	h.ServeHTTP(legacy, httptest.NewRequest("GET", "/v1/me/data-export", nil))
	if legacy.Code != 201 {
		t.Fatal("existing summary changed", legacy.Code)
	}
	unavailable := httptest.NewRecorder()
	h.ServeHTTP(unavailable, httptest.NewRequest("POST", "/v1/me/data-export-jobs", nil))
	if unavailable.Code != 503 {
		t.Fatal(unavailable.Code)
	}
	if _, e = configureAccountExports(context.Background(), nil, "development", func(k string) (string, bool) {
		if k == "ACCOUNT_EXPORT_ENABLED" {
			return "true", true
		}
		return "", false
	}); e == nil {
		t.Fatal("unpaired export capability enabled")
	}
}
func TestAccountExportKeyringAndProtectedInputsAreStrict(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))
	good := fmt.Sprintf(`{"current_version":2,"keys":[{"version":1,"key_base64":%q},{"version":2,"key_base64":%q}]}`, key, key)
	keys, current, e := decodeExportKeys([]byte(good))
	if e != nil || len(keys) != 2 || current != 2 {
		t.Fatal(current, e)
	}
	for _, bad := range []string{good + `{}`, `{"current_version":3,"keys":[]}`, fmt.Sprintf(`{"current_version":1,"keys":[{"version":1,"key_base64":%q},{"version":1,"key_base64":%q}]}`, key, key), fmt.Sprintf(`{"current_version":1,"keys":[{"version":1,"key_base64":%q}],"unknown":"ignored"}`, key)} {
		if _, _, e = decodeExportKeys([]byte(bad)); e == nil {
			t.Fatal("invalid keyring accepted")
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "keys")
	if e = os.WriteFile(path, []byte(good), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = privateExportFile(path, 16384); e != nil {
		t.Fatal(e)
	}
	if e = os.Chmod(path, 0644); e != nil {
		t.Fatal(e)
	}
	if _, e = privateExportFile(path, 16384); e == nil {
		t.Fatal("public keyring file accepted")
	}
	if e = os.Chmod(path, 0600); e != nil {
		t.Fatal(e)
	}
	link := filepath.Join(dir, "link")
	if e = os.Symlink(path, link); e != nil {
		t.Fatal(e)
	}
	if _, e = privateExportFile(link, 16384); e == nil {
		t.Fatal("symlink keyring accepted")
	}
}
