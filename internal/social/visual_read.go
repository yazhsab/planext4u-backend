package social

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

type visualBinding struct {
	owner, asset, post, ephemeral string
	retainedUntil                 time.Time
	kind                          string
}

func (service *PostgresService) ResolvePostMedia(actor Actor, postID, assetID string) (media.PrivatePresentation, error) {
	if !postgresSocialActor(actor) || !validCustomer(actor) || !socialUUID(postID) || !socialUUID(assetID) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	ctx, cancel := socialContext()
	defer cancel()
	binding, err := service.postVisualBinding(ctx, actor, postID, assetID)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	result, err := resolveVisual(ctx, service.mediaValidator, service.privateReadResolver, actor, binding)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	current, err := service.postVisualBinding(ctx, actor, postID, assetID)
	if err != nil || current != binding {
		return media.PrivatePresentation{}, ErrNotFound
	}
	return result, nil
}
func (service *PostgresService) postVisualBinding(ctx context.Context, actor Actor, postID, assetID string) (visualBinding, error) {
	value, err := scanSocialPost(service.pool.QueryRow(ctx, socialPostSelect+service.visiblePostsClause()+` AND p.id=$4 AND a.tenant_id=p.tenant_id AND a.country=p.country AND p.status='PUBLISHED' AND p.media_asset_ids @> ARRAY[$5::uuid]`, actor.TenantID, actor.Country, actor.Subject, postID, assetID))
	if errors.Is(err, pgx.ErrNoRows) {
		return visualBinding{}, ErrNotFound
	}
	if err != nil {
		return visualBinding{}, media.ErrDependency
	}
	return visualBinding{owner: value.Author.ID, asset: assetID, post: postID}, nil
}
func (service *PostgresService) ResolveEphemeralMedia(actor Actor, contentID string) (media.PrivatePresentation, error) {
	if !postgresSocialActor(actor) || !validCustomer(actor) || !socialUUID(contentID) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	ctx, cancel := socialContext()
	defer cancel()
	binding, err := service.ephemeralVisualBinding(ctx, actor, contentID)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	result, err := resolveVisual(ctx, service.mediaValidator, service.privateReadResolver, actor, binding)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	current, err := service.ephemeralVisualBinding(ctx, actor, contentID)
	if err != nil || current != binding {
		return media.PrivatePresentation{}, ErrNotFound
	}
	return result, nil
}
func (service *PostgresService) ephemeralVisualBinding(ctx context.Context, actor Actor, id string) (visualBinding, error) {
	var value visualBinding
	var expires, retained time.Time
	var highlighted bool
	err := service.pool.QueryRow(ctx, `SELECT e.author_identity_id::text,m.media_asset_id::text,m.kind,e.expires_at,e.highlighted,m.retention_until
 FROM social.ephemeral_content e JOIN social.profiles p ON p.identity_id=e.author_identity_id AND p.tenant_id=e.tenant_id AND p.country=e.country
 JOIN social.media_jobs m ON m.id=e.media_job_id AND m.tenant_id=e.tenant_id AND m.country=e.country AND m.owner_identity_id=e.author_identity_id
 WHERE e.id=$1 AND e.tenant_id=$2 AND e.country=$3 AND e.status='PUBLISHED' AND (e.highlighted OR e.expires_at>$4) AND m.state='READY' AND m.scan_status='CLEAN' AND m.kind IN('IMAGE','VIDEO') AND m.retention_until>$4
 AND NOT EXISTS(SELECT 1 FROM social.relationship_controls r WHERE r.tenant_id=e.tenant_id AND r.country=e.country AND r.control='BLOCK' AND ((r.actor_identity_id=$5 AND r.target_identity_id=e.author_identity_id) OR (r.actor_identity_id=e.author_identity_id AND r.target_identity_id=$5)))
 AND (e.author_identity_id=$5 OR NOT p.private OR EXISTS(SELECT 1 FROM social.follows f WHERE f.tenant_id=e.tenant_id AND f.country=e.country AND f.follower_identity_id=$5 AND f.following_identity_id=e.author_identity_id AND f.status='ACCEPTED'))`+service.ownerReadClause("e.tenant_id", "e.country", "e.author_identity_id"), id, actor.TenantID, actor.Country, service.Now(), actor.Subject).Scan(&value.owner, &value.asset, &value.kind, &expires, &highlighted, &retained)
	if errors.Is(err, pgx.ErrNoRows) {
		return visualBinding{}, ErrNotFound
	}
	if err != nil {
		return visualBinding{}, media.ErrDependency
	}
	value.ephemeral, value.retainedUntil = id, retained.UTC()
	if !highlighted && expires.Before(retained) {
		value.retainedUntil = expires.UTC()
	}
	return value, nil
}

func (service *Service) ResolvePostMedia(actor Actor, postID, assetID string) (media.PrivatePresentation, error) {
	if !validCustomer(actor) || !safeID(postID) || !safeID(assetID) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	service.mu.Lock()
	binding, err := service.postVisualBindingLocked(actor, postID, assetID)
	validator, resolver := service.mediaValidator, service.privateReadResolver
	service.mu.Unlock()
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	result, err := resolveVisual(context.Background(), validator, resolver, actor, binding)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	service.mu.Lock()
	current, err := service.postVisualBindingLocked(actor, postID, assetID)
	service.mu.Unlock()
	if err != nil || current != binding {
		return media.PrivatePresentation{}, ErrNotFound
	}
	return result, nil
}
func (service *Service) postVisualBindingLocked(actor Actor, id, asset string) (visualBinding, error) {
	value := service.posts[id]
	if value == nil || value.Status != PostPublished || service.profiles[value.Author.ID] == nil || !service.canViewPostLocked(actor, value) || service.muted[relationKey(actor.Subject, value.Author.ID)] || !member(asset, value.MediaAssetIDs) {
		return visualBinding{}, ErrNotFound
	}
	return visualBinding{owner: value.Author.ID, asset: asset, post: id}, nil
}
func (service *Service) ResolveEphemeralMedia(actor Actor, id string) (media.PrivatePresentation, error) {
	if !validCustomer(actor) || !safeID(id) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	service.mu.Lock()
	binding, err := service.ephemeralVisualBindingLocked(actor, id)
	validator, resolver := service.mediaValidator, service.privateReadResolver
	service.mu.Unlock()
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	result, err := resolveVisual(context.Background(), validator, resolver, actor, binding)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	service.mu.Lock()
	current, err := service.ephemeralVisualBindingLocked(actor, id)
	service.mu.Unlock()
	if err != nil || current != binding {
		return media.PrivatePresentation{}, ErrNotFound
	}
	return result, nil
}
func (service *Service) ephemeralVisualBindingLocked(actor Actor, id string) (visualBinding, error) {
	value := service.ephemeral[id]
	if value == nil || value.tenantID != actor.TenantID || value.country != actor.Country || value.Status != "PUBLISHED" || !value.Highlighted && !value.ExpiresAt.After(service.clock().UTC()) {
		return visualBinding{}, ErrNotFound
	}
	profile, job := service.profiles[value.Author.ID], service.mediaJobs[value.MediaJobID]
	if profile == nil || profile.tenantID != actor.TenantID || profile.country != actor.Country || service.isBlockedLocked(actor.Subject, profile.ID) || profile.Private && profile.ID != actor.Subject && !service.followAcceptedLocked(actor.Subject, profile.ID) || job == nil || job.tenantID != actor.TenantID || job.country != actor.Country || job.State != MediaReady || job.ScanStatus != "CLEAN" || job.OwnerID != profile.ID || job.AssetID != value.MediaAssetID || job.Kind != "IMAGE" && job.Kind != "VIDEO" || !job.RetentionUntil.After(service.clock().UTC()) {
		return visualBinding{}, ErrNotFound
	}
	retained := job.RetentionUntil
	if !value.Highlighted && value.ExpiresAt.Before(retained) {
		retained = value.ExpiresAt
	}
	return visualBinding{owner: profile.ID, asset: job.AssetID, ephemeral: id, retainedUntil: retained, kind: job.Kind}, nil
}

func resolveVisual(ctx context.Context, validator media.ReferenceValidator, resolver media.PrivateReadResolver, actor Actor, binding visualBinding) (media.PrivatePresentation, error) {
	if validator == nil || resolver == nil {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	purpose := media.PurposeSocialImage
	if binding.kind == "VIDEO" {
		purpose = media.PurposeSocialVideo
	}
	err := media.ValidatePrivateReference(ctx, validator, actor.TenantID, actor.Country, binding.owner, binding.asset, purpose)
	if binding.kind == "" && (errors.Is(err, media.ErrNotFound) || errors.Is(err, media.ErrConflict)) {
		purpose = media.PurposeSocialVideo
		err = media.ValidatePrivateReference(ctx, validator, actor.TenantID, actor.Country, binding.owner, binding.asset, purpose)
	}
	if err != nil {
		if errors.Is(err, media.ErrNotFound) || errors.Is(err, media.ErrConflict) {
			return media.PrivatePresentation{}, ErrNotFound
		}
		return media.PrivatePresentation{}, media.ErrDependency
	}
	claims := media.PrivateReadClaims{TenantID: actor.TenantID, Country: actor.Country, RequesterID: actor.Subject, OwnerID: binding.owner, AssetID: binding.asset, Purpose: purpose, PostID: binding.post, EphemeralID: binding.ephemeral}
	if !binding.retainedUntil.IsZero() {
		claims.ExpiresAt = binding.retainedUntil.Unix()
	}
	result, err := resolver.ResolvePrivateRead(ctx, claims)
	if errors.Is(err, media.ErrNotFound) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	if err != nil {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	return result, nil
}
