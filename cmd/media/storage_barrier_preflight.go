package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func runPrivateBarrierCheck(args []string, lookup func(string) (string, bool), output, diagnostic io.Writer, check func(context.Context, string, media.S3PrivateBarrierConfig) error) int {
	if len(args) != 1 {
		fmt.Fprintln(diagnostic, "Usage: media check-private-barrier <tenant-uuid>")
		return 2
	}
	tenant, err := uuid.Parse(args[0])
	region := requiredValue(lookup, "AWS_REGION")
	if err != nil || tenant == uuid.Nil || tenant.String() != args[0] || region == "" {
		fmt.Fprintln(diagnostic, "A canonical tenant UUID and the AWS region are required.")
		return 2
	}
	scope := media.S3PrivateBarrierConfig{
		Bucket: requiredValue(lookup, "MEDIA_PRIVATE_BARRIER_BUCKET"), TenantID: tenant,
		UploadRoleARN: requiredValue(lookup, "MEDIA_PRIVATE_BARRIER_UPLOAD_ROLE_ARN"),
		WorkerRoleARN: requiredValue(lookup, "MEDIA_PRIVATE_BARRIER_WORKER_ROLE_ARN"),
	}
	if _, err := media.S3PrivateBarrierBucketPolicy(scope); err != nil || scope.Bucket == requiredValue(lookup, "MEDIA_BUCKET") {
		fmt.Fprintln(diagnostic, "Dedicated barrier storage and two distinct role ARNs are required.")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	passed := check(ctx, region, scope) == nil
	facts := struct {
		StorageReadChecksPass bool `json:"storage_read_checks_passed"`
		ErasureActivationOK   bool `json:"erasure_activation_ready"`
	}{StorageReadChecksPass: passed}
	if json.NewEncoder(output).Encode(facts) != nil || !passed {
		return 1
	}
	return 0
}

func checkPrivateBarrierStorage(ctx context.Context, region string, scope media.S3PrivateBarrierConfig) error {
	config, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(region),
		awsconfig.WithHTTPClient(&http.Client{Timeout: 5 * time.Second}),
	)
	if err != nil {
		return err
	}
	return media.CheckS3PrivateBarrierStorage(ctx, s3.NewFromConfig(config), scope)
}
