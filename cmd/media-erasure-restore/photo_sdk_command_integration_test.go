//go:build integration && (linux || darwin)

package main

import (
	"context"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/photorecoveryfixture"
)

// This entry point exists only in an integration-test binary. The production
// executable has no fixture flag, endpoint override or credential escape hatch.
func TestPhotoRecoverySDKCommandProcess(t *testing.T) {
	path := os.Getenv("P4U_PHOTO_RECOVERY_SDK_CLI_FIXTURE")
	if path == "" {
		t.Skip("invoked only by the restored-owner command gate")
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) != 2 || !strings.HasSuffix(args[1], "-photo-recovery") {
		t.Fatal("invalid fixture command")
	}
	approvedPhotoProduction.loadAWS = func(ctx context.Context, b media.DeliveryPhotoStorageBinding) (aws.Config, error) {
		return photorecoveryfixture.Config(ctx, path, b)
	}
	syscall.Umask(0077)
	os.Exit(run(t.Context(), args[1:], os.Getenv, os.Stdout, os.Stderr, nil))
}
