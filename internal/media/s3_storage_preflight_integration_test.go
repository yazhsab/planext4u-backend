//go:build integration

package media

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/google/uuid"
)

func TestPrivateStoragePreflightAgainstObjectStore(t *testing.T) {
	endpoint := os.Getenv("MEDIA_S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("disposable loopback MinIO fixture was not set")
	}
	location, err := url.Parse(endpoint)
	if err != nil || location.Scheme != "http" || location.Hostname() != "127.0.0.1" ||
		location.Port() == "" || location.Path != "" || location.User != nil || location.RawQuery != "" || location.Fragment != "" {
		t.Fatal("storage preflight fixture requires a disposable loopback MinIO endpoint")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	region := "us-east-1"
	root := credentials.NewStaticCredentialsProvider(os.Getenv("MEDIA_S3_TEST_ACCESS_KEY"), os.Getenv("MEDIA_S3_TEST_SECRET_KEY"), "")
	clientFor := func(provider aws.CredentialsProvider) *s3.Client {
		return s3.New(s3.Options{Region: region, BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
			Credentials: provider, Retryer: aws.NopRetryer{}})
	}
	admin := clientFor(root)
	tenant := uuid.New()
	privatePrefix := "tenants/" + tenant.String() + "/owners/"
	neighbor := "tenants/" + uuid.NewString() + "/owners/" + uuid.NewString() + "/media/" + uuid.NewString()
	bucket := createPurgeScratchBucket(t, ctx, admin, true, neighbor)
	version := putPurgeScratchVersion(t, ctx, admin, bucket, neighbor, "unrelated synthetic version", "", nil)
	if !validInventoryToken(version) {
		t.Fatal("scratch provider did not create a real version")
	}
	sessionPolicy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":["s3:GetBucketVersioning","s3:GetBucketObjectLockConfiguration","s3:GetLifecycleConfiguration"],"Resource":"arn:aws:s3:::%s"},
		{"Effect":"Allow","Action":"s3:ListBucketVersions","Resource":"arn:aws:s3:::%s",
		"Condition":{"StringLike":{"s3:prefix":"%s*/media/*"}}}]}`, bucket, bucket, privatePrefix)
	stsClient := sts.New(sts.Options{Region: region, BaseEndpoint: aws.String(endpoint), Credentials: root, Retryer: aws.NopRetryer{}})
	session, err := stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn: aws.String("arn:aws:iam::000000000000:role/p4u-storage-preflight"), RoleSessionName: aws.String("p4u-storage-read-only"),
		Policy: aws.String(sessionPolicy), DurationSeconds: aws.Int32(900),
	})
	if err != nil || session == nil || session.Credentials == nil {
		t.Fatalf("scoped MinIO session unavailable: %s", purgeProviderCode(err))
	}
	token := session.Credentials
	client := clientFor(credentials.NewStaticCredentialsProvider(aws.ToString(token.AccessKeyId), aws.ToString(token.SecretAccessKey), aws.ToString(token.SessionToken)))
	adapter, err := NewS3Adapter(client, bucket, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := adapter.CheckPrivateStorage(ctx, tenant)
	if err != nil || !facts.StorageReadChecksPass || facts.ErasureActivationOK || facts.Versioning != "ENABLED" ||
		facts.ObjectLock != "ENABLED" || facts.ExactPrefixListing != "VERIFIED" || facts.LifecycleExpiration != "NO_OVERLAP" {
		t.Fatalf("scoped storage evidence = %+v, error = %v", facts, err)
	}
	for _, prefix := range []string{"", neighbor} {
		if _, err := client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(prefix)}); purgeProviderCode(err) != "AccessDenied" {
			t.Fatal("scoped read session could list outside its tenant owner namespace")
		}
	}
	if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(neighbor), VersionId: aws.String(version)}); purgeProviderCode(err) != "AccessDenied" {
		t.Fatal("read-only storage session could delete a scratch object version")
	}
	if _, err := admin.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(neighbor), VersionId: aws.String(version)}); err != nil {
		t.Fatal("neighboring scratch version was changed")
	}
	if _, err := admin.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{Bucket: aws.String(bucket),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{{
			ID: aws.String("scratch-overlapping-expiration"), Status: types.ExpirationStatusEnabled,
			Filter:                      &types.LifecycleRuleFilter{Prefix: aws.String(strings.TrimSuffix(privatePrefix, "/"))},
			NoncurrentVersionExpiration: &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(30)},
		}}}}); err != nil {
		t.Fatalf("configure disposable lifecycle rule: %s", purgeProviderCode(err))
	}
	facts, err = adapter.CheckPrivateStorage(ctx, tenant)
	if !errors.Is(err, ErrDependency) || facts.LifecycleExpiration != "OVERLAP" || facts.StorageReadChecksPass {
		t.Fatalf("overlapping provider lifecycle was not blocked: %+v, error = %v", facts, err)
	}
	t.Log("scoped read-only session verified enabled versioning and Object Lock; denied bucket-wide listing, neighboring list and delete; flagged overlapping lifecycle")
}
