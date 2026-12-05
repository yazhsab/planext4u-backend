package social

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
)

type OwnerProfile struct {
	Profile
	Revision int64 `json:"revision"`
}
type OwnerProfileRequest struct {
	AvatarAssetID *string `json:"avatar_asset_id,omitempty"`
	DisplayName   string  `json:"display_name"`
	Bio           string  `json:"bio"`
	Private       *bool   `json:"private"`
}
type OwnerProfiles interface {
	OwnProfile(Actor) (OwnerProfile, error)
	UpdateOwnProfile(Actor, string, int64, OwnerProfileRequest) (OwnerProfile, bool, error)
}

func (handler *Handler) registerOwnerProfiles(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/social/me/profile", handler.ownProfile)
	mux.HandleFunc("POST /v1/social/me/profile", handler.updateOwnProfile)
}
func (handler *Handler) ownProfile(w http.ResponseWriter, r *http.Request) {
	actor, ok := socialActor(w, r)
	if !ok {
		return
	}
	service, ok := handler.service.(OwnerProfiles)
	if !ok {
		handler.problem(w, r, ErrForbidden)
		return
	}
	value, err := service.OwnProfile(actor)
	if err != nil {
		handler.problem(w, r, err)
		return
	}
	writeOwnerProfile(w, value, false)
}
func (handler *Handler) updateOwnProfile(w http.ResponseWriter, r *http.Request) {
	actor, revision, ok := socialMutation(w, r)
	if !ok {
		return
	}
	service, ok := handler.service.(OwnerProfiles)
	if !ok {
		handler.problem(w, r, ErrForbidden)
		return
	}
	var input OwnerProfileRequest
	if !decodeSocialJSON(w, r, &input) {
		return
	}
	value, replay, err := service.UpdateOwnProfile(actor, r.Header.Get("Idempotency-Key"), revision, input)
	if err != nil {
		handler.problem(w, r, err)
		return
	}
	writeOwnerProfile(w, value, replay)
}
func validOwnerProfile(input OwnerProfileRequest) bool {
	name := strings.TrimSpace(input.DisplayName)
	if input.Private == nil || len([]rune(name)) < 2 || len([]rune(name)) > 80 || len([]rune(input.Bio)) > 500 {
		return false
	}
	for _, char := range name {
		if unicode.IsControl(char) {
			return false
		}
	}
	for _, char := range input.Bio {
		if unicode.IsControl(char) && char != '\n' {
			return false
		}
	}
	return true
}
func ownerProfileFingerprint(revision int64, input OwnerProfileRequest) string {
	return digest(struct {
		Revision int64
		Request  OwnerProfileRequest
	}{revision, input})
}
func loadOwnProfile(ctx context.Context, query interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, actor Actor, lock bool) (OwnerProfile, error) {
	suffix := ""
	if lock {
		suffix = " FOR UPDATE"
	}
	var value OwnerProfile
	err := query.QueryRow(ctx, `SELECT identity_id::text,handle,display_name,bio,COALESCE(avatar_asset_id::text,''),private,verified,follower_count,following_count,revision FROM social.profiles WHERE tenant_id=$1 AND country=$2 AND identity_id=$3`+suffix, actor.TenantID, actor.Country, actor.Subject).Scan(&value.ID, &value.Handle, &value.DisplayName, &value.Bio, &value.AvatarAssetID, &value.Private, &value.Verified, &value.FollowerCount, &value.FollowingCount, &value.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return OwnerProfile{}, ErrNotFound
	}
	value.Relationship = "SELF"
	value.tenantID, value.country = actor.TenantID, actor.Country
	value.AllowedActions = []string{"EDIT", "PRIVACY"}
	return value, err
}
func (service *PostgresService) OwnProfile(actor Actor) (OwnerProfile, error) {
	if !postgresSocialActor(actor) || !validCustomer(actor) {
		return OwnerProfile{}, ErrForbidden
	}
	ctx, cancel := socialContext()
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return OwnerProfile{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = service.ensureProfile(ctx, tx, actor); err != nil {
		return OwnerProfile{}, err
	}
	value, err := loadOwnProfile(ctx, tx, actor, false)
	if err != nil {
		return OwnerProfile{}, err
	}
	return value, tx.Commit(ctx)
}
func (service *PostgresService) UpdateOwnProfile(actor Actor, key string, revision int64, input OwnerProfileRequest) (OwnerProfile, bool, error) {
	if !postgresSocialActor(actor) || !validCustomer(actor) || !validKey(key) || revision < 1 || !validOwnerProfile(input) {
		return OwnerProfile{}, false, ErrInvalidRequest
	}
	ctx, cancel := socialContext()
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return OwnerProfile{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	const operation = "owner-profile"
	if err = socialCommandLock(ctx, tx, actor, operation, key); err != nil {
		return OwnerProfile{}, false, err
	}
	if err = service.ensureProfile(ctx, tx, actor); err != nil {
		return OwnerProfile{}, false, err
	}
	current, err := loadOwnProfile(ctx, tx, actor, true)
	if err != nil {
		return OwnerProfile{}, false, err
	}
	fingerprint := ownerProfileFingerprint(revision, input)
	var receipt OwnerProfile
	if found, err := service.loadSocialReplay(ctx, tx, actor, operation, key, fingerprint, &receipt); err != nil {
		return OwnerProfile{}, false, err
	} else if found {
		return current, true, nil
	}
	if current.Revision != revision {
		return OwnerProfile{}, false, ErrConflict
	}
	if input.AvatarAssetID != nil && *input.AvatarAssetID != "" {
		if !socialUUID(*input.AvatarAssetID) {
			return OwnerProfile{}, false, ErrInvalidRequest
		}
		if err := service.validateOwnerAvatar(ctx, actor, *input.AvatarAssetID); err != nil {
			return OwnerProfile{}, false, err
		}
	}
	current.DisplayName = strings.TrimSpace(input.DisplayName)
	current.Bio = strings.TrimSpace(input.Bio)
	current.Private = *input.Private
	current.Revision++
	if input.AvatarAssetID != nil {
		current.AvatarAssetID = *input.AvatarAssetID
	}
	_, err = tx.Exec(ctx, `UPDATE social.profiles SET display_name=$4,bio=$5,private=$6,revision=$7,updated_at=$8,avatar_asset_id=NULLIF($9,'')::uuid WHERE tenant_id=$1 AND country=$2 AND identity_id=$3`, actor.TenantID, actor.Country, actor.Subject, current.DisplayName, current.Bio, current.Private, current.Revision, service.Now(), current.AvatarAssetID)
	if err != nil {
		return OwnerProfile{}, false, err
	}
	if err = storeSocialReplay(ctx, tx, actor, operation, key, fingerprint, current, service.Now()); err != nil {
		return OwnerProfile{}, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return OwnerProfile{}, false, mapSocialError(err)
	}
	return current, false, nil
}
func (service *Service) OwnProfile(actor Actor) (OwnerProfile, error) {
	if !validCustomer(actor) {
		return OwnerProfile{}, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	profile := service.profiles[actor.Subject]
	if profile == nil || profile.tenantID != actor.TenantID || profile.country != actor.Country {
		return OwnerProfile{}, ErrNotFound
	}
	revision := service.ownerProfileRevision(actor.Subject)
	return OwnerProfile{Profile: service.presentProfileLocked(actor.Subject, profile), Revision: revision}, nil
}
func (service *Service) ownerProfileRevision(id string) int64 {
	if service.ownerProfileRevisions == nil {
		service.ownerProfileRevisions = map[string]int64{}
	}
	if service.ownerProfileRevisions[id] == 0 {
		service.ownerProfileRevisions[id] = 1
	}
	return service.ownerProfileRevisions[id]
}
func (service *Service) UpdateOwnProfile(actor Actor, key string, revision int64, input OwnerProfileRequest) (OwnerProfile, bool, error) {
	if !validCustomer(actor) || !validKey(key) || revision < 1 || !validOwnerProfile(input) {
		return OwnerProfile{}, false, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	profile := service.profiles[actor.Subject]
	if profile == nil || profile.tenantID != actor.TenantID || profile.country != actor.Country {
		return OwnerProfile{}, false, ErrNotFound
	}
	scope := idempotencyScope(actor, "owner-profile", key)
	fingerprint := ownerProfileFingerprint(revision, input)
	currentRevision := service.ownerProfileRevision(actor.Subject)
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != fingerprint {
			return OwnerProfile{}, false, ErrIdempotencyConflict
		}
		return OwnerProfile{Profile: service.presentProfileLocked(actor.Subject, profile), Revision: currentRevision}, true, nil
	}
	if revision != currentRevision {
		return OwnerProfile{}, false, ErrConflict
	}
	if input.AvatarAssetID != nil {
		if *input.AvatarAssetID != "" {
			ctx, cancel := context.WithTimeout(context.Background(), socialOperationTimeout)
			defer cancel()
			if err := service.validateOwnerAvatar(ctx, actor, *input.AvatarAssetID); err != nil {
				return OwnerProfile{}, false, err
			}
		}
		profile.AvatarAssetID = *input.AvatarAssetID
	}
	profile.DisplayName = strings.TrimSpace(input.DisplayName)
	profile.Bio = strings.TrimSpace(input.Bio)
	profile.Private = *input.Private
	service.ownerProfileRevisions[actor.Subject]++
	value := OwnerProfile{Profile: service.presentProfileLocked(actor.Subject, profile), Revision: currentRevision + 1}
	service.idempotency[scope] = idempotentResult{fingerprint: fingerprint, resourceID: actor.Subject}
	return value, false, nil
}

func writeOwnerProfile(w http.ResponseWriter, value OwnerProfile, replay bool) {
	w.Header().Set("ETag", `"`+strconv.FormatInt(value.Revision, 10)+`"`)
	writeSocialReplay(w, http.StatusOK, value, replay)
}
