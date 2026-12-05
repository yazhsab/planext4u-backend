package localverticals

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func (service *PostgresService) SetPrivateReadResolver(resolver media.PrivateReadResolver) {
	service.privateReadResolver = resolver
}
func (service *PostgresService) ResolveHomeMedia(actor Actor, listingID, assetID string) (media.PrivatePresentation, error) {
	return service.resolveListingMedia(actor, listingID, assetID, true)
}
func (service *PostgresService) ResolveClassifiedMedia(actor Actor, listingID, assetID string) (media.PrivatePresentation, error) {
	if service.classifiedVendorDiscovery.Load() {
		return service.ResolveClassifiedMediaAt(actor, listingID, assetID, "")
	}
	if service.classifiedGeography.Load() {
		if !postgresLocalActor(actor) || !localUUID(listingID) {
			return media.PrivatePresentation{}, ErrNotFound
		}
		ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
		defer cancel()
		value, err := loadClassified(ctx, service.pool, actor.TenantID, actor.Country, listingID, false)
		if errors.Is(err, pgx.ErrNoRows) {
			return media.PrivatePresentation{}, ErrNotFound
		}
		if err != nil {
			return media.PrivatePresentation{}, err
		}
		if err = classifiedLegacyBusinessGuard(ctx, service.pool, actor, value.OwnerID, value.PublisherKind); err != nil {
			return media.PrivatePresentation{}, err
		}
	}
	return service.resolveListingMedia(actor, listingID, assetID, false)
}
func (service *PostgresService) resolveListingMedia(actor Actor, listingID, assetID string, home bool) (media.PrivatePresentation, error) {
	if !postgresLocalActor(actor) || !browserReader(actor) || !localUUID(listingID) || !localUUID(assetID) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	owner, status := "", ""
	images := []string{}
	var expires time.Time
	verified := false
	var verifiedUntil time.Time
	if home {
		err := service.pool.QueryRow(ctx, `SELECT h.owner_identity_id::text,h.status,h.media_asset_ids::text[],COALESCE(v.status='VERIFIED' AND v.valid_until>$4,false),COALESCE(v.valid_until,'epoch'::timestamptz) FROM local_verticals.home_listings h LEFT JOIN local_verticals.owner_verifications v ON v.tenant_id=h.tenant_id AND v.country=h.country AND v.owner_identity_id=h.owner_identity_id WHERE h.id=$1 AND h.tenant_id=$2 AND h.country=$3`, listingID, actor.TenantID, actor.Country, service.Now()).Scan(&owner, &status, &images, &verified, &verifiedUntil)
		if errors.Is(err, pgx.ErrNoRows) {
			return media.PrivatePresentation{}, ErrNotFound
		}
		if err != nil {
			return media.PrivatePresentation{}, err
		}
		if owner != actor.Subject && (status != "ACTIVE" || !verified) {
			return media.PrivatePresentation{}, ErrNotFound
		}
	} else {
		err := service.pool.QueryRow(ctx, `SELECT owner_identity_id::text,status,media_asset_ids::text[],expires_at FROM local_verticals.classified_listings WHERE id=$1 AND tenant_id=$2 AND country=$3`, listingID, actor.TenantID, actor.Country).Scan(&owner, &status, &images, &expires)
		if errors.Is(err, pgx.ErrNoRows) {
			return media.PrivatePresentation{}, ErrNotFound
		}
		if err != nil {
			return media.PrivatePresentation{}, err
		}
		if owner != actor.Subject && (status != "PUBLISHED" || !expires.After(service.Now())) {
			return media.PrivatePresentation{}, ErrNotFound
		}
	}
	if home {
		if err := service.guardHomeOwner(ctx, service.pool, actor.TenantID, actor.Country, owner); err != nil {
			return media.PrivatePresentation{}, err
		}
	}
	bound := false
	for _, id := range images {
		if id == assetID {
			bound = true
			break
		}
	}
	if !bound {
		return media.PrivatePresentation{}, ErrNotFound
	}
	if service.privateReadResolver == nil {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	purpose := media.PurposeClassifiedImage
	if home {
		purpose = media.PurposeHomeListing
	}
	if err := media.ValidatePrivateReference(ctx, service.mediaValidator, actor.TenantID, actor.Country, owner, assetID, purpose); err != nil {
		return media.PrivatePresentation{}, err
	}
	deadline := service.Now().Add(time.Minute)
	if home && owner != actor.Subject && verifiedUntil.Before(deadline) {
		deadline = verifiedUntil
	}
	if !home && owner != actor.Subject && expires.Before(deadline) {
		deadline = expires
	}
	presentation, err := service.privateReadResolver.ResolvePrivateRead(ctx, media.PrivateReadClaims{TenantID: actor.TenantID, Country: actor.Country, RequesterID: actor.Subject, OwnerID: owner, AssetID: assetID, Purpose: purpose, ListingID: listingID, ExpiresAt: deadline.Unix()})
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	if home && service.homeOwnerPrivacy.Load() {
		current, err := service.Home(actor, listingID)
		if err != nil {
			return media.PrivatePresentation{}, err
		}
		linked := false
		for _, id := range current.MediaAssetIDs {
			if id == assetID {
				linked = true
				break
			}
		}
		if current.OwnerID != owner || !linked {
			return media.PrivatePresentation{}, ErrNotFound
		}
	}
	return presentation, nil
}
