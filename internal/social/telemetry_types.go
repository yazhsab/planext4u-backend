package social

import (
	"context"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

const SetRewardPolicy = "SET_SOCIAL_REWARD_POLICY"
const (
	ContentPost      = "POST"
	ContentReel      = "REEL"
	ContentStory     = "STORY"
	ContentCreator   = "CREATOR"
	MetricView       = "QUALIFIED_VIEW"
	MetricLike       = "LIKE"
	MetricComment    = "COMMENT"
	MetricShare      = "SHARE"
	MetricSubscriber = "SUBSCRIBER_CONVERSION"
)

type RewardAuthorization struct{ TenantID, Country, ChangeID, RequestedBy, ApprovedBy, Reason string }
type CreatorRewardRule struct {
	ID                   string `json:"id"`
	SourceKind           string `json:"source_kind"`
	Metric               string `json:"metric"`
	UniqueActorThreshold int64  `json:"unique_actor_threshold"`
	Points               int64  `json:"points"`
}
type CreatorRewardPolicy struct {
	ID                     string              `json:"id"`
	Revision               int64               `json:"revision"`
	Enabled                bool                `json:"enabled"`
	SubscriberConversion   string              `json:"subscriber_conversion,omitempty"`
	MinimumViewSeconds     int64               `json:"minimum_view_seconds"`
	ViewSessionTTLSeconds  int64               `json:"view_session_ttl_seconds"`
	RewardExpirySeconds    int64               `json:"reward_expiry_seconds"`
	CreatorDailyPointsCap  int64               `json:"creator_daily_points_cap"`
	TelemetryRetentionDays int64               `json:"telemetry_retention_days"`
	Rules                  []CreatorRewardRule `json:"rules"`
}
type CreatorRewardPolicyInput struct {
	ExpectedRevision       int64               `json:"expected_revision"`
	Enabled                bool                `json:"enabled"`
	SubscriberConversion   string              `json:"subscriber_conversion,omitempty"`
	MinimumViewSeconds     int64               `json:"minimum_view_seconds"`
	ViewSessionTTLSeconds  int64               `json:"view_session_ttl_seconds"`
	RewardExpirySeconds    int64               `json:"reward_expiry_seconds"`
	CreatorDailyPointsCap  int64               `json:"creator_daily_points_cap"`
	TelemetryRetentionDays int64               `json:"telemetry_retention_days"`
	Rules                  []CreatorRewardRule `json:"rules"`
}
type QualifiedViewSession struct {
	ID           string    `json:"id"`
	Token        string    `json:"token"`
	Sequence     int64     `json:"sequence"`
	SourceKind   string    `json:"source_kind"`
	SourceID     string    `json:"source_id"`
	QualifyAfter time.Time `json:"qualify_after"`
	ExpiresAt    time.Time `json:"expires_at"`
}
type QualifiedViewResult struct {
	Qualified bool `json:"qualified"`
	Replayed  bool `json:"replayed"`
}
type ContentTelemetry struct {
	WindowStartedAt time.Time `json:"window_started_at"`
	SnapshotAt      time.Time `json:"snapshot_at"`
	SourceKind      string    `json:"source_kind"`
	SourceID        string    `json:"source_id"`
	QualifiedViews  int64     `json:"qualified_views"`
	UniqueLikes     int64     `json:"unique_likes"`
	UniqueComments  int64     `json:"unique_comments"`
	UniqueShares    int64     `json:"unique_shares"`
	NewSubscribers  int64     `json:"new_subscribers"`
}
type CreatorEnrollment struct {
	Revision  int64     `json:"revision"`
	Enrolled  bool      `json:"enrolled"`
	UpdatedAt time.Time `json:"updated_at"`
}
type CreatorReward struct {
	ID                  string    `json:"id"`
	SourceKind          string    `json:"source_kind"`
	SourceID            string    `json:"source_id"`
	RuleID              string    `json:"rule_id"`
	Metric              string    `json:"metric"`
	Threshold           int64     `json:"threshold"`
	QualifiedActorCount int64     `json:"qualified_actor_count"`
	Points              int64     `json:"points"`
	State               string    `json:"state"`
	EarnedAt            time.Time `json:"earned_at"`
	ExpiresAt           time.Time `json:"expires_at"`
}
type CreatorRewardPage struct {
	ProgramAvailable bool              `json:"program_available"`
	ProgramReason    string            `json:"program_reason,omitempty"`
	Enrollment       CreatorEnrollment `json:"enrollment"`
	Items            []CreatorReward   `json:"items"`
	NextCursor       string            `json:"next_cursor,omitempty"`
	HasMore          bool              `json:"has_more"`
}
type CreatorPolicyWorkspace struct {
	Country             string                `json:"country"`
	Policies            []CreatorRewardPolicy `json:"policies"`
	PendingClaims       int64                 `json:"pending_claims"`
	WaitingBudgetClaims int64                 `json:"waiting_budget_claims"`
	AppliedClaims       int64                 `json:"applied_claims"`
	RejectedClaims      int64                 `json:"rejected_claims"`
}
type CreatorRewarder interface {
	CreatorThresholdReady(context.Context) error
	RewardCreatorThreshold(wallet.Scope, string, string, string, int64, time.Time) (wallet.LedgerEntry, bool, error)
	FindCreditByCommand(context.Context, wallet.Scope, string) (wallet.LedgerEntry, bool, error)
	EngagementRewardLimits() wallet.RewardPolicy
}

// Playback evidence is first-party device telemetry, not proof of a human viewer.
type ViewPulse struct {
	Token      string `json:"token"`
	Sequence   int64  `json:"sequence"`
	Foreground bool   `json:"foreground"`
	Playing    bool   `json:"playing"`
	PositionMS int64  `json:"position_ms"`
}
type CreatorEligibility struct {
	Available  bool                 `json:"available"`
	Eligible   bool                 `json:"eligible"`
	Reason     string               `json:"reason,omitempty"`
	Enrollment CreatorEnrollment    `json:"enrollment"`
	Program    *CreatorProgramTerms `json:"program,omitempty"`
	SnapshotAt *time.Time           `json:"snapshot_at,omitempty"`
}

// CreatorProgramTerms exposes only the approved earning rules. Operational
// telemetry settings, encrypted context and administrative approvals stay inside
// the owner. Confirmed rewards retain their original amounts and expiry.
type CreatorProgramTerms struct {
	ID                    string              `json:"id"`
	Revision              int64               `json:"revision"`
	PublishedAt           time.Time           `json:"published_at"`
	MinimumViewSeconds    int64               `json:"minimum_view_seconds"`
	RewardExpirySeconds   int64               `json:"reward_expiry_seconds"`
	CreatorDailyPointsCap int64               `json:"creator_daily_points_cap"`
	DailyLimitTimezone    string              `json:"daily_limit_timezone"`
	SubscriberConversion  string              `json:"subscriber_conversion,omitempty"`
	Rules                 []CreatorRewardRule `json:"rules"`
}
