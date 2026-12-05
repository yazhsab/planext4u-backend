package social

import (
	"errors"
	"testing"
	"time"
)

func TestPendingVoiceIsSenderOnlyAndReleasedOnlyByApproval(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	service := socialServiceAt(t, func() time.Time { return now })
	sender := socialActorFor("customer-synthetic-001", "CUSTOMER", false)
	receiver := socialActorFor("customer-private-001", "CUSTOMER", false)
	moderator := socialActorFor("moderator-001", "MODERATOR", true)
	conversation, _, err := service.OpenConversation(sender, "pending-voice-conversation", receiver.Subject)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.AcceptConversation(receiver, "pending-voice-accept-001", conversation.ID); err != nil {
		t.Fatal(err)
	}
	for _, clean := range []bool{true, false} {
		key := "voice-approved-0001"
		if !clean {
			key = "voice-rejected-0001"
		}
		job, _, err := service.CreateMedia(sender, key, CreateMediaRequest{AssetID: key, Kind: "VOICE"})
		if err != nil {
			t.Fatal(err)
		}
		message, _, err := service.SendMessage(sender, key+"-send", conversation.ID, SendMessageRequest{VoiceMediaID: job.ID})
		if err != nil || message.Status != "PENDING_REVIEW" {
			t.Fatalf("pending %+v %v", message, err)
		}
		if _, err := service.ResolveVoiceMessage(receiver, conversation.ID, message.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("pending voice readable: %v", err)
		}
		hidden, err := service.Messages(receiver, conversation.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range hidden {
			if item.ID == message.ID {
				t.Fatal("unmoderated voice visible")
			}
		}
		if _, _, err = service.ProcessMedia(moderator, key+"-process", job.ID, ProcessMediaRequest{Clean: clean}); err != nil {
			t.Fatal(err)
		}
		visible, err := service.Messages(receiver, conversation.ID)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range visible {
			if item.ID == message.ID {
				found = item.Status == "DELIVERED"
			}
		}
		if found != clean {
			t.Fatalf("moderation clean=%v delivered=%v", clean, found)
		}
	}
}
