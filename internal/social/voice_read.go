package social

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func (service *PostgresService) SetPrivateReadResolver(resolver media.PrivateReadResolver) {
	service.privateReadResolver = resolver
}
func (service *Service) SetPrivateReadResolver(resolver media.PrivateReadResolver) {
	service.privateReadResolver = resolver
}
func (service *PostgresService) ResolveVoiceMessage(actor Actor, conversationID, messageID string) (media.PrivatePresentation, error) {
	if !postgresSocialActor(actor) || !validCustomer(actor) || !socialUUID(conversationID) || !socialUUID(messageID) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	ctx, cancel := socialContext()
	defer cancel()
	var assetID, owner string
	var retainedUntil time.Time
	// Accepted DM membership grants access; profile-private flags alone do not
	// revoke an explicitly accepted conversation. Either direction of block does.
	err := service.pool.QueryRow(ctx, `SELECT m.media_asset_id::text,d.sender_identity_id::text,m.retention_until
 FROM social.direct_messages d JOIN social.media_jobs m ON m.id=d.voice_media_job_id AND m.tenant_id=d.tenant_id AND m.country=d.country
 JOIN social.conversations c ON c.id=d.conversation_id AND c.tenant_id=d.tenant_id AND c.country=d.country
 WHERE d.id=$1 AND d.conversation_id=$2 AND d.tenant_id=$3 AND d.country=$4
 AND c.status='ACCEPTED' AND c.participant_ids @> ARRAY[$5::uuid]
 AND d.sender_identity_id=ANY(c.participant_ids) AND d.status='DELIVERED'
 AND m.owner_identity_id=d.sender_identity_id AND m.kind='VOICE' AND m.state='READY' AND m.retention_until>$6
 AND NOT EXISTS (SELECT 1 FROM social.relationship_controls r WHERE r.tenant_id=c.tenant_id AND r.country=c.country AND r.control='BLOCK' AND r.actor_identity_id=ANY(c.participant_ids) AND r.target_identity_id=ANY(c.participant_ids))`, messageID, conversationID, actor.TenantID, actor.Country, actor.Subject, service.Now()).Scan(&assetID, &owner, &retainedUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	if err != nil {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	return resolveVoiceRead(ctx, service.privateReadResolver, actor, conversationID, messageID, owner, assetID, retainedUntil)
}
func (service *Service) ResolveVoiceMessage(actor Actor, conversationID, messageID string) (media.PrivatePresentation, error) {
	if !validCustomer(actor) || !safeID(conversationID) || !safeID(messageID) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	service.mu.Lock()
	conversation := service.conversations[conversationID]
	if conversation == nil || conversation.tenantID != actor.TenantID || conversation.country != actor.Country || conversation.Status != "ACCEPTED" || len(conversation.ParticipantIDs) != 2 || !member(actor.Subject, conversation.ParticipantIDs) || service.isBlockedLocked(conversation.ParticipantIDs[0], conversation.ParticipantIDs[1]) {
		service.mu.Unlock()
		return media.PrivatePresentation{}, ErrNotFound
	}
	var message DirectMessage
	for _, value := range service.messages[conversationID] {
		if value.ID == messageID {
			message = value
			break
		}
	}
	job := service.mediaJobs[message.VoiceMediaID]
	if message.ID == "" || message.tenantID != actor.TenantID || message.country != actor.Country || message.Status != "DELIVERED" || !member(message.SenderID, conversation.ParticipantIDs) || job == nil || job.tenantID != actor.TenantID || job.country != actor.Country || job.OwnerID != message.SenderID || job.Kind != "VOICE" || job.State != MediaReady || !job.RetentionUntil.After(service.clock().UTC()) {
		service.mu.Unlock()
		return media.PrivatePresentation{}, ErrNotFound
	}
	owner, assetID, retainedUntil, resolver := job.OwnerID, job.AssetID, job.RetentionUntil, service.privateReadResolver
	service.mu.Unlock()
	return resolveVoiceRead(context.Background(), resolver, actor, conversationID, messageID, owner, assetID, retainedUntil)
}
func resolveVoiceRead(ctx context.Context, resolver media.PrivateReadResolver, actor Actor, conversationID, messageID, owner, assetID string, retainedUntil time.Time) (media.PrivatePresentation, error) {
	if resolver == nil {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	result, err := resolver.ResolvePrivateRead(ctx, media.PrivateReadClaims{TenantID: actor.TenantID, Country: actor.Country, RequesterID: actor.Subject, OwnerID: owner, AssetID: assetID, Purpose: media.PurposeSocialVoice, ConversationID: conversationID, MessageID: messageID, ExpiresAt: retainedUntil.Unix()})
	if errors.Is(err, media.ErrNotFound) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	if err != nil {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	return result, nil
}
func (handler *Handler) resolveVoiceMessage(writer http.ResponseWriter, request *http.Request) {
	actor, ok := socialActor(writer, request)
	if !ok {
		return
	}
	defer request.Body.Close()
	var input struct{}
	decoder := json.NewDecoder(io.LimitReader(request.Body, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		handler.problem(writer, request, ErrInvalidRequest)
		return
	}
	service, supported := handler.service.(interface {
		ResolveVoiceMessage(Actor, string, string) (media.PrivatePresentation, error)
	})
	if !supported {
		handler.problem(writer, request, media.ErrDependency)
		return
	}
	result, err := service.ResolveVoiceMessage(actor, request.PathValue("conversation_id"), request.PathValue("message_id"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeSocialJSON(writer, http.StatusOK, result)
}
