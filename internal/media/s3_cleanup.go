package media

import (
	"context"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type s3AssetListingAPI interface {
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

func (adapter *S3Adapter) DeleteAssetObjects(ctx context.Context, tenantID, ownerID, assetID string) error {
	if ctx == nil || !safeID(tenantID) || !safeID(ownerID) || !safeID(assetID) {
		return ErrInvalidRequest
	}
	root := objectKey(tenantID, ownerID, assetID)
	if !validObjectKey(root) {
		return ErrInvalidRequest
	}
	client, ok := adapter.client.(s3AssetListingAPI)
	if !ok {
		return ErrDependency
	}
	// The deletion queue has already tombstoned the asset and waited out its
	// upload grant/worker lease. Remove the raw root first: some S3-compatible
	// namespace walkers otherwise treat that object as a leaf and hide its
	// server-only descendants from listing.
	if err := adapter.Delete(ctx, root); err != nil {
		return err
	}
	prefix := root + "/"
	var token *string
	for range 100 {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(adapter.bucket), Prefix: aws.String(prefix), ContinuationToken: token, MaxKeys: aws.Int32(1000)})
		if err != nil || page == nil {
			return ErrDependency
		}
		for _, item := range page.Contents {
			key := aws.ToString(item.Key)
			// Do not trust a dependency response to widen the canonical namespace.
			if !strings.HasPrefix(key, prefix) || !validObjectKey(key) {
				return ErrDependency
			}
			if err = adapter.Delete(ctx, key); err != nil {
				return err
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			return nil
		}
		if aws.ToString(page.NextContinuationToken) == "" || aws.ToString(page.NextContinuationToken) == aws.ToString(token) {
			return ErrDependency
		}
		token = page.NextContinuationToken
	}
	return ErrDependency
}
