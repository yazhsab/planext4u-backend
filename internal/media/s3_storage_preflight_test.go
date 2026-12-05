package media

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

func TestS3PrivateStoragePreflight(t *testing.T) {
	for _, test := range []struct {
		name, version, listingError, lifecycleRules, lockError string
		wantListing, wantLifecycle, wantLock                   string
		pass                                                   bool
	}{
		{"enabled with no lifecycle", "Enabled", "", "", "", "VERIFIED", "NO_OVERLAP", "ENABLED", true},
		{"lock disabled", "Enabled", "", "", "ObjectLockConfigurationNotFoundError", "VERIFIED", "NO_OVERLAP", "DISABLED", true},
		{"suspended", "Suspended", "", "", "", "VERIFIED", "NO_OVERLAP", "ENABLED", false},
		{"unversioned", "", "", "", "", "VERIFIED", "NO_OVERLAP", "ENABLED", false},
		{"listing denied", "Enabled", "AccessDenied", "", "", "UNVERIFIED", "NO_OVERLAP", "ENABLED", false},
		{"lock denied", "Enabled", "", "", "AccessDenied", "VERIFIED", "NO_OVERLAP", "UNVERIFIED", false},
		{"lifecycle denied", "Enabled", "", "AccessDenied", "", "VERIFIED", "UNVERIFIED", "ENABLED", false},
		{"broad expiration", "Enabled", "", `<Rule><Filter/><Status>Enabled</Status><Expiration><Days>30</Days></Expiration></Rule>`, "", "VERIFIED", "OVERLAP", "ENABLED", false},
		{"noncurrent owner expiration", "Enabled", "", `<Rule><Filter><And><Prefix>tenants/TENANT/owners/x/</Prefix><Tag><Key>x</Key><Value>y</Value></Tag></And></Filter><Status>Enabled</Status><NoncurrentVersionExpiration><NoncurrentDays>30</NoncurrentDays></NoncurrentVersionExpiration></Rule>`, "", "VERIFIED", "OVERLAP", "ENABLED", false},
		{"disjoint and disabled", "Enabled", "", `<Rule><Filter><Prefix>tenants/other/</Prefix></Filter><Status>Enabled</Status><Expiration><Days>30</Days></Expiration></Rule><Rule><Filter/><Status>Disabled</Status><Expiration><Days>30</Days></Expiration></Rule>`, "", "VERIFIED", "NO_OVERLAP", "ENABLED", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			tenant := uuid.New()
			privatePrefix := "tenants/" + tenant.String() + "/owners/"
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/preflight-bucket" {
					t.Errorf("unexpected provider method or path: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected provider request", http.StatusBadRequest)
					return
				}
				query := r.URL.Query()
				providerError := func(code string, status int) {
					w.WriteHeader(status)
					fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
				}
				switch {
				case query.Has("versioning"):
					fmt.Fprintf(w, "<VersioningConfiguration><Status>%s</Status></VersioningConfiguration>", test.version)
				case query.Has("versions"):
					probe := strings.Split(strings.TrimPrefix(query.Get("prefix"), privatePrefix), "/")
					if !strings.HasPrefix(query.Get("prefix"), privatePrefix) || len(probe) != 3 ||
						uuid.Validate(probe[0]) != nil || probe[1] != "media" || uuid.Validate(probe[2]) != nil ||
						query.Get("max-keys") != "1" || query.Has("key-marker") {
						t.Error("version probe was broader than one synthetic exact key")
					}
					if test.listingError != "" {
						providerError(test.listingError, http.StatusForbidden)
						return
					}
					fmt.Fprint(w, "<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>")
				case query.Has("object-lock"):
					switch test.lockError {
					case "":
						fmt.Fprint(w, "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>")
					case "AccessDenied":
						providerError(test.lockError, http.StatusForbidden)
					default:
						providerError(test.lockError, http.StatusNotFound)
					}
				case query.Has("lifecycle"):
					switch test.lifecycleRules {
					case "":
						providerError("NoSuchLifecycleConfiguration", http.StatusNotFound)
					case "AccessDenied":
						providerError(test.lifecycleRules, http.StatusForbidden)
					default:
						fmt.Fprintf(w, "<LifecycleConfiguration>%s</LifecycleConfiguration>", strings.ReplaceAll(test.lifecycleRules, "TENANT", tenant.String()))
					}
				default:
					t.Error("unexpected provider probe")
					http.Error(w, "unexpected provider query", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			adapter, err := NewS3Adapter(s3.New(s3.Options{Region: "ap-south-1", BaseEndpoint: aws.String(server.URL), UsePathStyle: true,
				Credentials: credentials.NewStaticCredentialsProvider("synthetic", "test-only", "")}), "preflight-bucket", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			if err = adapter.RequirePrivateUploadWriteFence(); !errors.Is(err, ErrPrivateUploadWriteFenceRequired) || requests.Load() != 0 {
				t.Fatalf("direct presign guard did not fail before provider access: %v", err)
			}
			facts, err := adapter.CheckPrivateStorage(t.Context(), tenant)
			if (err == nil) != test.pass || facts.StorageReadChecksPass != test.pass || facts.ErasureActivationOK ||
				facts.ExactPrefixListing != test.wantListing || facts.LifecycleExpiration != test.wantLifecycle ||
				facts.ObjectLock != test.wantLock || requests.Load() != 4 {
				t.Fatalf("observations = %+v, error = %v, requests = %d", facts, err, requests.Load())
			}
		})
	}
}
