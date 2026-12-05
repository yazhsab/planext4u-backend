package social

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

type AvatarReader interface {
	ResolveAvatar(context.Context, Actor, string, string) (media.PrivatePresentation, error)
}

func (handler *Handler) registerAvatarReads(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/social/profiles/{profile_id}/avatar:resolve", handler.resolveAvatar)
}
func (handler *Handler) resolveAvatar(w http.ResponseWriter, r *http.Request) {
	actor, ok := socialActor(w, r)
	if !ok {
		return
	}
	var input struct {
		AssetID string `json:"asset_id"`
	}
	if !decodeSocialJSON(w, r, &input) {
		return
	}
	reader, ok := handler.service.(AvatarReader)
	if !ok {
		handler.problem(w, r, media.ErrDependency)
		return
	}
	value, err := reader.ResolveAvatar(r.Context(), actor, r.PathValue("profile_id"), input.AssetID)
	if err != nil {
		handler.problem(w, r, err)
		return
	}
	writeSocialJSON(w, http.StatusOK, value)
}
func (service *PostgresService) authorizeAvatar(ctx context.Context, actor Actor, profileID, assetID string) error {
	var exists bool
	err := service.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM social.profiles p WHERE p.identity_id=$4 AND p.avatar_asset_id=$5 AND p.tenant_id=$1 AND p.country=$2`+service.ownerReadClause("p.tenant_id", "p.country", "p.identity_id")+` AND (p.identity_id=$3 OR NOT p.private OR EXISTS(SELECT 1 FROM social.follows f WHERE f.tenant_id=p.tenant_id AND f.country=p.country AND f.follower_identity_id=$3 AND f.following_identity_id=p.identity_id AND f.status='ACCEPTED')) AND NOT EXISTS(SELECT 1 FROM social.relationship_controls b WHERE b.tenant_id=p.tenant_id AND b.country=p.country AND b.control='BLOCK' AND ((b.actor_identity_id=$3 AND b.target_identity_id=p.identity_id) OR (b.actor_identity_id=p.identity_id AND b.target_identity_id=$3))))`, actor.TenantID, actor.Country, actor.Subject, profileID, assetID).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	return nil
}
func (service *PostgresService) ResolveAvatar(ctx context.Context, actor Actor, profileID, assetID string) (media.PrivatePresentation, error) {
	if ctx == nil || !postgresSocialActor(actor) || !validCustomer(actor) || !socialUUID(profileID) || !socialUUID(assetID) {
		return media.PrivatePresentation{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := service.authorizeAvatar(ctx, actor, profileID, assetID); err != nil {
		return media.PrivatePresentation{}, err
	}
	value, err := resolveAvatar(ctx, service.privateReadResolver, service.clock, actor, profileID, assetID)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	// Privacy or avatar binding may change while the authority was resolving.
	if err = service.authorizeAvatar(ctx, actor, profileID, assetID); err != nil {
		return media.PrivatePresentation{}, err
	}
	return value, nil
}
func (service *Service) authorizeAvatar(actor Actor, profileID, assetID string) error {
	service.mu.Lock()
	defer service.mu.Unlock()
	profile := service.profiles[profileID]
	if profile == nil || profile.tenantID != actor.TenantID || profile.country != actor.Country || profile.AvatarAssetID != assetID || service.isBlockedLocked(actor.Subject, profileID) || profile.Private && actor.Subject != profileID && !service.followAcceptedLocked(actor.Subject, profileID) {
		return ErrNotFound
	}
	return nil
}
func (service *Service) ResolveAvatar(ctx context.Context, actor Actor, profileID, assetID string) (media.PrivatePresentation, error) {
	if ctx == nil || !validCustomer(actor) || !safeID(profileID) || !safeID(assetID) {
		return media.PrivatePresentation{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := service.authorizeAvatar(actor, profileID, assetID); err != nil {
		return media.PrivatePresentation{}, err
	}
	value, err := resolveAvatar(ctx, service.privateReadResolver, service.clock, actor, profileID, assetID)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	if err = service.authorizeAvatar(actor, profileID, assetID); err != nil {
		return media.PrivatePresentation{}, err
	}
	return value, nil
}
func resolveAvatar(ctx context.Context, resolver media.PrivateReadResolver, clock func() time.Time, actor Actor, profileID, assetID string) (media.PrivatePresentation, error) {
	if resolver == nil {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	value, err := resolver.ResolvePrivateRead(ctx, media.PrivateReadClaims{TenantID: actor.TenantID, Country: actor.Country, RequesterID: actor.Subject, OwnerID: profileID, AssetID: assetID, Purpose: media.PurposeAvatar, ProfileID: profileID, ExpiresAt: clock().UTC().Add(time.Minute).Unix(), Audience: "SOCIAL_AVATAR"})
	if errors.Is(err, media.ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	if err != nil {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	parsed, parseErr := url.Parse(value.URL)
	if value.AssetID != assetID || parseErr != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || !value.ExpiresAt.After(clock().UTC()) || value.ExpiresAt.After(clock().UTC().Add(time.Minute)) || (value.ContentType != "image/jpeg" && value.ContentType != "image/png") || value.Width < 1 || value.Width > 4096 || value.Height < 1 || value.Height > 4096 {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	return value, nil
}
