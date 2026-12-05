//go:build integration

package integrationfixture

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

// ReadyDeliveryPhoto gives SQL reference guards the same scope that a
// synthetic external Media validator attests. No storage object is created.
func ReadyDeliveryPhoto(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenant, country, rider, task, asset string, ready time.Time) {
	t.Helper()
	source := strings.Repeat("a", 64)
	key := "tenants/" + tenant + "/owners/" + rider + "/media/" + asset + "/" + media.PrivateProcessingVersion + "/" + source
	if _, err := pool.Exec(ctx, `INSERT INTO media.assets(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,
		checksum_sha256,status,classification,created_at,updated_at,purpose,lifecycle_state,upload_expires_at,ready_at,
		version,resource_id,processed_at,private_processing_version,processing_source_sha256)
		VALUES($1,$2,$3,$4,$5,'image/png',9,repeat('b',64),'READY','CONFIDENTIAL',$6,$7,'DELIVERY_PHOTO','READY',
			$8,$7,3,$9,$7,$10,$11)`, asset, tenant, country, rider, key, ready.Add(-time.Minute), ready,
		ready.Add(time.Minute), task, media.PrivateProcessingVersion, source); err != nil {
		t.Fatal(err)
	}
}
