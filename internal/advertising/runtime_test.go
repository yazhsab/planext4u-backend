package advertising

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAdvertisingRuntimeConfigurationIsOptionalPairedAndProtected(t *testing.T) {
	for _, values := range []map[string]string{{"ADMOB_PUBLISHER_ID": "pub-1234567890123456"}, {"ADMOB_OAUTH_CREDENTIALS_FILE": "/no"}, {"ADVERTISING_ADMISSION_KEY_FILE": "/no"}, {"ADVERTISING_REDIS_URL_FILE": "/no"}, {"ADMOB_PUBLISHER_ID": "invented", "ADMOB_OAUTH_CREDENTIALS_FILE": "/no"}} {
		if _, e := LoadRuntime(func(k string) (string, bool) { v, ok := values[k]; return v, ok }); e == nil {
			t.Fatal("partial credential configuration accepted")
		}
	}
	c, e := LoadRuntime(func(string) (string, bool) { return "", false })
	if e != nil || c.PublisherID != "" || c.AdmissionKeyFile != "" || c.DiagnosticLimit != 120 {
		t.Fatal(c, e)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "protected")
	if e = os.WriteFile(p, []byte("synthetic"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = protectedFile(p, 9); e != nil {
		t.Fatal(e)
	}
	if _, e = protectedFile(p, 8); e == nil {
		t.Fatal("oversized secret accepted")
	}
	if e = os.Chmod(p, 0644); e != nil {
		t.Fatal(e)
	}
	if _, e = protectedFile(p, 9); e == nil {
		t.Fatal("public secret accepted")
	}
	if e = os.Chmod(p, 0600); e != nil {
		t.Fatal(e)
	}
	link := filepath.Join(dir, "link")
	if e = os.Symlink(p, link); e != nil {
		t.Fatal(e)
	}
	if _, e = protectedFile(link, 9); e == nil {
		t.Fatal("symlink secret accepted")
	}
}
