package social

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"testing"
	"time"
)

type voiceResolverFixture struct {
	claims []media.PrivateReadClaims
	fail   bool
}

func (resolver *voiceResolverFixture) ResolvePrivateRead(_ context.Context, claims media.PrivateReadClaims) (media.PrivatePresentation, error) {
	resolver.claims = append(resolver.claims, claims)
	if resolver.fail {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	return media.PrivatePresentation{AssetID: claims.AssetID, URL: "https://private.example/short-lived", ContentType: "audio/mp4", ExpiresAt: time.Unix(claims.ExpiresAt, 0)}, nil
}
func TestVoiceReadAuthorizesMessageParticipantsBlocksAndRetention(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	service := socialServiceAt(t, func() time.Time { return now })
	sender := socialActorFor("customer-synthetic-001", "CUSTOMER", false)
	receiver := socialActorFor("customer-private-001", "CUSTOMER", false)
	moderator := socialActorFor("moderator-001", "MODERATOR", true)
	conversation, _, err := service.OpenConversation(sender, "voice-read-conversation-001", receiver.Subject)
	if err != nil {
		t.Fatal(err)
	}
	conversation, _, err = service.AcceptConversation(receiver, "voice-read-accept-000001", conversation.ID)
	if err != nil {
		t.Fatal(err)
	}
	voice, _, err := service.CreateMedia(sender, "voice-read-media-000001", CreateMediaRequest{AssetID: "voice-asset-001", Kind: "VOICE"})
	if err != nil {
		t.Fatal(err)
	}
	voice, _, err = service.ProcessMedia(moderator, "voice-read-process-0001", voice.ID, ProcessMediaRequest{Clean: true})
	if err != nil {
		t.Fatal(err)
	}
	message, _, err := service.SendMessage(sender, "voice-read-message-0001", conversation.ID, SendMessageRequest{VoiceMediaID: voice.ID})
	if err != nil {
		t.Fatal(err)
	}
	resolver := &voiceResolverFixture{}
	service.SetPrivateReadResolver(resolver)
	for _, actor := range []Actor{sender, receiver} {
		if _, err := service.ResolveVoiceMessage(actor, conversation.ID, message.ID); err != nil {
			t.Fatal(err)
		}
	}
	if len(resolver.claims) != 2 || resolver.claims[1].RequesterID != receiver.Subject || resolver.claims[1].OwnerID != sender.Subject || resolver.claims[1].AssetID != voice.AssetID {
		t.Fatalf("noncanonical read grant: %+v", resolver.claims)
	}
	outsider := socialActorFor("customer-public-002", "CUSTOMER", false)
	if _, err := service.ResolveVoiceMessage(outsider, conversation.ID, message.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider voice read: %v", err)
	}
	wrongScope := receiver
	wrongScope.Country = "NG"
	if _, err := service.ResolveVoiceMessage(wrongScope, conversation.ID, message.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-country voice read: %v", err)
	}
	resolver.fail = true
	if _, err := service.ResolveVoiceMessage(receiver, conversation.ID, message.ID); !errors.Is(err, media.ErrDependency) {
		t.Fatalf("resolver outage ignored: %v", err)
	}
	resolver.fail = false
	service.mediaJobs[voice.ID].RetentionUntil = now
	if _, err := service.ResolveVoiceMessage(receiver, conversation.ID, message.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired voice read: %v", err)
	}
	service.mediaJobs[voice.ID].RetentionUntil = now.Add(time.Hour)
	if _, _, err := service.SetRelationship(receiver, "voice-read-block-000001", sender.Subject, "BLOCK"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveVoiceMessage(sender, conversation.ID, message.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blocked voice read: %v", err)
	}
}
