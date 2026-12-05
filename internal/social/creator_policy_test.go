package social

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func validCreatorPolicyForTest() CreatorRewardPolicy {
	return CreatorRewardPolicy{ID: uuid.NewString(), Revision: 1, Enabled: true, MinimumViewSeconds: 2, ViewSessionTTLSeconds: 60, RewardExpirySeconds: 86400, CreatorDailyPointsCap: 100, TelemetryRetentionDays: 7, Rules: []CreatorRewardRule{{ID: uuid.NewString(), SourceKind: ContentPost, Metric: MetricView, UniqueActorThreshold: 2, Points: 10}}}
}
func TestCreatorPolicyRequiresExplicitConversionAndActualWalletLimits(t *testing.T) {
	p := validCreatorPolicyForTest()
	if !rewardPolicyValid(p) {
		t.Fatal("valid explicit policy rejected")
	}
	subscriber := p
	subscriber.Rules = []CreatorRewardRule{{ID: uuid.NewString(), SourceKind: ContentCreator, Metric: MetricSubscriber, UniqueActorThreshold: 1, Points: 10}}
	if rewardPolicyValid(subscriber) {
		t.Fatal("invented subscriber conversion definition")
	}
	subscriber.SubscriberConversion = "ACCEPTED_FOLLOW"
	if !rewardPolicyValid(subscriber) {
		t.Fatal("explicit canonical follow definition rejected")
	}
	subscriber.SubscriberConversion = "PAID_SUBSCRIBER"
	if rewardPolicyValid(subscriber) {
		t.Fatal("undefined paid conversion accepted")
	}
	service := &PostgresService{}
	if service.validateCreatorPolicyLimits(p) != ErrRewardsUnavailable {
		t.Fatal("nil rewarder widened wallet cap")
	}
	if e := service.SetCreatorPolicyLimits(wallet.RewardPolicy{DailyDeviceCap: 5}); e != nil {
		t.Fatal(e)
	}
	if service.validateCreatorPolicyLimits(p) != ErrInvalidRequest {
		t.Fatal("unpayable award exceeds actual device cap")
	}
	for name, mutate := range map[string]func(*CreatorRewardPolicy){"duplicate-rule": func(p *CreatorRewardPolicy) { p.Rules = append(p.Rules, p.Rules[0]) }, "empty-enabled": func(p *CreatorRewardPolicy) { p.Rules = nil }, "too-long-view": func(p *CreatorRewardPolicy) { p.MinimumViewSeconds = 301 }, "unbounded-retention": func(p *CreatorRewardPolicy) { p.TelemetryRetentionDays = 91 }, "unsupported-story-award": func(p *CreatorRewardPolicy) { p.Rules[0].SourceKind = ContentStory }} {
		t.Run(name, func(t *testing.T) {
			p := validCreatorPolicyForTest()
			mutate(&p)
			if rewardPolicyValid(p) {
				t.Fatal("invalid policy accepted")
			}
		})
	}
}
func TestCreatorViewTokenBindsSessionDeviceSequenceAndRotatingKey(t *testing.T) {
	s := &PostgresService{}
	keys := map[string][]byte{"creator.key.0001": []byte(strings.Repeat("x", 32)), "creator.key.0002": []byte(strings.Repeat("y", 32))}
	if e := s.SetCreatorDeviceKeys(keys, "creator.key.0001"); e != nil {
		t.Fatal(e)
	}
	a := Actor{TenantID: uuid.NewString(), Country: "IN", Subject: uuid.NewString(), DeviceReference: "private-device", SessionID: "private-session"}
	id := uuid.NewString()
	token, e := s.viewToken(a, id, 3)
	if e != nil || !s.checkViewToken(a, id, 3, token) {
		t.Fatalf("token roundtrip %v", e)
	}
	for _, other := range []Actor{{TenantID: uuid.NewString(), Country: a.Country, Subject: a.Subject, DeviceReference: a.DeviceReference, SessionID: a.SessionID}, {TenantID: a.TenantID, Country: "NG", Subject: a.Subject, DeviceReference: a.DeviceReference, SessionID: a.SessionID}, {TenantID: a.TenantID, Country: a.Country, Subject: uuid.NewString(), DeviceReference: a.DeviceReference, SessionID: a.SessionID}, {TenantID: a.TenantID, Country: a.Country, Subject: a.Subject, DeviceReference: "other-device", SessionID: a.SessionID}, {TenantID: a.TenantID, Country: a.Country, Subject: a.Subject, DeviceReference: a.DeviceReference, SessionID: "other-session"}} {
		if s.checkViewToken(other, id, 3, token) {
			t.Fatal("cross scope playback token accepted")
		}
	}
	if s.checkViewToken(a, id, 4, token) || s.checkViewToken(a, uuid.NewString(), 3, token) {
		t.Fatal("wrong source sequence accepted")
	}
	parts := strings.Split(token, ".")
	cipher, _ := base64.RawURLEncoding.DecodeString(parts[1])
	cipher[len(cipher)-1] ^= 1
	if s.checkViewToken(a, id, 3, parts[0]+"."+base64.RawURLEncoding.EncodeToString(cipher)) {
		t.Fatal("tampered token accepted")
	}
	if e = s.SetCreatorDeviceKeys(keys, "creator.key.0002"); e != nil || !s.checkViewToken(a, id, 3, token) {
		t.Fatal("key rotation broke retained token")
	}
	if e = s.SetCreatorDeviceKeys(map[string][]byte{"creator.key.0002": keys["creator.key.0002"]}, "creator.key.0002"); e != nil || s.checkViewToken(a, id, 3, token) {
		t.Fatal("retired key still authorized")
	}
}
