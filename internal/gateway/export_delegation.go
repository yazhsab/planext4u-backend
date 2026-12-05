package gateway

import (
	"net/http"
	"regexp"
	"strings"
)

const exportBearerKey contextKey = "verified_export_bearer"

var exportJobID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var exportDataset = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}\.[a-z][a-z0-9_-]{0,63}$`)

// Only the new export boundary receives the verified original credential. The
// coordinator encrypts it for asynchronous, same-owner source GETs. All other
// upstream requests retain the established credential-stripping behavior.
func exportDelegationPath(r *http.Request) bool {
	if r.URL.EscapedPath() != r.URL.Path {
		return false
	}
	p := r.URL.Path
	if p == "/v1/me/data-export-jobs" {
		return r.Method == http.MethodGet || r.Method == http.MethodPost
	}
	if strings.HasPrefix(p, "/v1/me/data-export-jobs/") {
		parts := strings.Split(strings.TrimPrefix(p, "/v1/me/data-export-jobs/"), "/")
		if !exportJobID.MatchString(parts[0]) {
			return false
		}
		return len(parts) == 1 && r.Method == http.MethodGet || len(parts) == 2 && (parts[1] == "resume" && r.Method == http.MethodPost || parts[1] == "download" && r.Method == http.MethodGet)
	}
	if r.Method != http.MethodGet {
		return false
	}
	if p == "/v1/export-sources/identity/authority" {
		return true
	}
	parts := strings.Split(strings.TrimPrefix(p, "/v1/export-sources/"), "/")
	if !strings.HasPrefix(p, "/v1/export-sources/") || len(parts) != 2 || !exportDataset.MatchString(parts[1]) {
		return false
	}
	switch parts[0] {
	case "identity", "transaction", "administration", "catalog", "media", "notification", "support":
		return strings.HasPrefix(parts[1], parts[0]+".")
	}
	return false
}
func forwardExportBearer(out http.Header, r *http.Request) {
	if exportDelegationPath(r) {
		if token, ok := r.Context().Value(exportBearerKey).(string); ok && token != "" {
			out.Set("Authorization", "Bearer "+token)
		}
	}
}
