package media

import "context"

// AssetObjectDeleter removes current objects only from the canonical asset
// namespace. Storage version retention remains an environment policy.
type AssetObjectDeleter interface {
	DeleteAssetObjects(context.Context, string, string, string) error
}
