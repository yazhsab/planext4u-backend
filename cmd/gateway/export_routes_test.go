package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func exportRoutesFixture() map[string]string {
	return map[string]string{
		"/v1/export-sources/identity":       "http://identity:8083",
		"/v1/export-sources/transaction":    "http://transaction:8086",
		"/v1/export-sources/catalog":        "http://catalog:8085",
		"/v1/export-sources/media":          "http://media:8087",
		"/v1/export-sources/notification":   "http://notification:8089",
		"/v1/export-sources/support":        "http://support:8092",
		"/v1/export-sources/administration": "http://admin:8090",
		"/v1/me":                            "http://identity:8083",
		"/v1/catalog":                       "http://catalog:8085",
	}
}
func encodeExportRoutes(t *testing.T, routes map[string]string) string {
	t.Helper()
	b, e := json.Marshal(routes)
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}

func TestRequiredExportRoutesRejectMissingOwnerDespiteDefaultFallback(t *testing.T) {
	t.Parallel()
	for _, owner := range []string{"identity", "transaction", "catalog", "media", "notification", "support", "administration"} {
		t.Run(owner, func(t *testing.T) {
			v := validRuntimeValues()
			v["ACCOUNT_EXPORT_ROUTES_REQUIRED"] = "true"
			routes := exportRoutesFixture()
			prefix := "/v1/export-sources/" + owner
			delete(routes, prefix)
			v["UPSTREAM_ROUTES"] = encodeExportRoutes(t, routes)
			v["UPSTREAM_URL"] = "http://transaction:8086"
			_, e := loadRuntimeConfig(mapLookup(v))
			if e == nil || !strings.Contains(e.Error(), prefix) {
				t.Fatalf("missing explicit owner route was accepted or misreported: %v", e)
			}
		})
	}
}

func TestRequiredExportRoutesNeedExactPrefixes(t *testing.T) {
	t.Parallel()
	for _, replacement := range []string{"/v1/export-sources", "/v1/export-source/identity", "/v1/export-sources/identity2", "/v1/export-sources/identity/authority", "/v1/export-sources/identity/"} {
		t.Run(replacement, func(t *testing.T) {
			v := validRuntimeValues()
			v["ACCOUNT_EXPORT_ROUTES_REQUIRED"] = "true"
			routes := exportRoutesFixture()
			delete(routes, "/v1/export-sources/identity")
			routes[replacement] = "http://identity:8083"
			v["UPSTREAM_ROUTES"] = encodeExportRoutes(t, routes)
			if _, e := loadRuntimeConfig(mapLookup(v)); e == nil {
				t.Fatal("non-exact owner prefix accepted")
			}
		})
	}
}

func TestRequiredExportRoutesPreserveExistingTrustAndRoutingConfiguration(t *testing.T) {
	t.Parallel()
	for _, environment := range []string{"development", "production"} {
		t.Run(environment, func(t *testing.T) {
			v := validRuntimeValues()
			v["APP_ENV"] = environment
			if environment == "production" {
				v["UPSTREAM_URL"] = "http://transaction:8086"
				v["JWT_ISSUER"] = "https://identity.production.example"
			}
			v["ACCOUNT_EXPORT_ROUTES_REQUIRED"] = "true"
			routes := exportRoutesFixture()
			v["UPSTREAM_ROUTES"] = encodeExportRoutes(t, routes)
			c, e := loadRuntimeConfig(mapLookup(v))
			if e != nil || !c.exportRoutesRequired || len(c.upstreamRoutes) != len(routes) {
				t.Fatal(c.exportRoutesRequired, e)
			}
			for prefix, origin := range routes {
				if c.upstreamRoutes[prefix].String() != origin {
					t.Fatal("route altered", prefix)
				}
			}
		})
	}
	for _, origin := range []string{"http://public.example", "https://user:secret@identity.example", "https://identity.example/private", "https://identity.example?token=secret"} {
		t.Run(origin, func(t *testing.T) {
			v := validRuntimeValues()
			v["APP_ENV"] = "production"
			v["JWT_ISSUER"] = "https://identity.production.example"
			v["UPSTREAM_URL"] = "http://transaction:8086"
			v["ACCOUNT_EXPORT_ROUTES_REQUIRED"] = "true"
			routes := exportRoutesFixture()
			routes["/v1/export-sources/identity"] = origin
			v["UPSTREAM_ROUTES"] = encodeExportRoutes(t, routes)
			_, e := loadRuntimeConfig(mapLookup(v))
			if e == nil {
				t.Fatal("unsafe source origin accepted")
			}
			if strings.Contains(e.Error(), "secret") {
				t.Fatal("unsafe origin leaked into error")
			}
		})
	}
}

func TestExportRouteGuardDefaultsOffAndRejectsAmbiguousFlags(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"unset", "", "false"} {
		t.Run("off-"+flag, func(t *testing.T) {
			v := validRuntimeValues()
			if flag != "unset" {
				v["ACCOUNT_EXPORT_ROUTES_REQUIRED"] = flag
			}
			v["UPSTREAM_ROUTES"] = `{"/v1/me":"http://identity:8083"}`
			c, e := loadRuntimeConfig(mapLookup(v))
			if e != nil || c.exportRoutesRequired || len(c.upstreamRoutes) != 1 {
				t.Fatal(c.exportRoutesRequired, e)
			}
		})
	}
	for _, flag := range []string{"TRUE", "1", "yes", "false true"} {
		t.Run(flag, func(t *testing.T) {
			v := validRuntimeValues()
			v["ACCOUNT_EXPORT_ROUTES_REQUIRED"] = flag
			if _, e := loadRuntimeConfig(mapLookup(v)); e == nil || !strings.Contains(e.Error(), "ACCOUNT_EXPORT_ROUTES_REQUIRED") {
				t.Fatal("ambiguous export capability accepted", e)
			}
		})
	}
}
