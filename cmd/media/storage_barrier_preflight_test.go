package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/media"
)

func TestPrivateBarrierPreflightRequiresDedicatedScopeAndNeverAuthorizesErasure(t *testing.T) {
	t.Parallel()
	const tenant = "11111111-1111-4111-8111-111111111111"
	values := map[string]string{
		"AWS_REGION": "ap-south-1", "MEDIA_BUCKET": "primary-media",
		"MEDIA_PRIVATE_BARRIER_BUCKET":          "dedicated-erasure",
		"MEDIA_PRIVATE_BARRIER_UPLOAD_ROLE_ARN": "arn:aws:iam::111111111111:role/Upload",
		"MEDIA_PRIVATE_BARRIER_WORKER_ROLE_ARN": "arn:aws:iam::111111111111:role/Worker",
	}
	lookup := func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
	for _, tc := range []struct {
		name, tenant, primaryBucket string
		providerErr                 error
		wantExit                    int
	}{
		{name: "verified", tenant: tenant, primaryBucket: "primary-media"},
		{name: "provider denied", tenant: tenant, primaryBucket: "primary-media", providerErr: errors.New("provider secret"), wantExit: 1},
		{name: "shared bucket", tenant: tenant, primaryBucket: "dedicated-erasure", wantExit: 2},
		{name: "nil tenant", tenant: "00000000-0000-0000-0000-000000000000", primaryBucket: "primary-media", wantExit: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values["MEDIA_BUCKET"] = tc.primaryBucket
			var output, diagnostic bytes.Buffer
			calls := 0
			exit := runPrivateBarrierCheck([]string{tc.tenant}, lookup, &output, &diagnostic,
				func(ctx context.Context, region string, scope media.S3PrivateBarrierConfig) error {
					calls++
					if _, ok := ctx.Deadline(); !ok || region != "ap-south-1" || scope.TenantID.String() != tenant ||
						scope.Bucket != "dedicated-erasure" || len(scope.SealKey) != 0 {
						t.Fatal("unsafe preflight arguments")
					}
					return tc.providerErr
				})
			if exit != tc.wantExit {
				t.Fatalf("exit = %d, want %d", exit, tc.wantExit)
			}
			if exit == 2 {
				if calls != 0 || output.Len() != 0 {
					t.Fatal("invalid scope reached the provider")
				}
				return
			}
			var facts map[string]bool
			if calls != 1 || json.Unmarshal(output.Bytes(), &facts) != nil ||
				len(facts) != 2 || facts["erasure_activation_ready"] ||
				facts["storage_read_checks_passed"] != (exit == 0) ||
				strings.Contains(output.String()+diagnostic.String(), "provider secret") {
				t.Fatal("unexpected or sensitive preflight output")
			}
		})
	}
}
