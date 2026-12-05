package social

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrRewardsUnavailable = errors.New("social reward authority or setup is unavailable")

func decodeRewardJSON(b []byte, v any) bool {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}
func rewardUUID(v string) bool {
	u, e := uuid.Parse(v)
	return e == nil && u != uuid.Nil && u.String() == v
}
func rewardScope(t, c string) bool { return rewardUUID(t) && countryPattern.MatchString(c) }
func ruleValid(r CreatorRewardRule) bool {
	if !rewardUUID(r.ID) || r.UniqueActorThreshold < 1 || r.UniqueActorThreshold > 10000 || r.Points < 1 || r.Points > 1_000_000_000 {
		return false
	}
	if r.SourceKind == ContentCreator {
		return r.Metric == MetricSubscriber
	}
	if r.SourceKind != ContentPost && r.SourceKind != ContentReel {
		return false
	}
	return r.Metric == MetricView || r.Metric == MetricLike || r.Metric == MetricComment || r.Metric == MetricShare
}
func rewardPolicyValid(p CreatorRewardPolicy) bool {
	if !rewardUUID(p.ID) || p.Revision < 1 || p.MinimumViewSeconds < 1 || p.MinimumViewSeconds > 300 || p.ViewSessionTTLSeconds <= p.MinimumViewSeconds || p.ViewSessionTTLSeconds > 3600 || p.RewardExpirySeconds < 86400 || p.RewardExpirySeconds > 94608000 || p.CreatorDailyPointsCap < 1 || p.CreatorDailyPointsCap > 1_000_000_000 || p.TelemetryRetentionDays < 1 || p.TelemetryRetentionDays > 90 || len(p.Rules) > 16 || p.Enabled && len(p.Rules) == 0 {
		return false
	}
	if p.SubscriberConversion != "" && p.SubscriberConversion != "ACCEPTED_FOLLOW" {
		return false
	}
	seen := map[string]bool{}
	for _, r := range p.Rules {
		if r.Metric == MetricSubscriber && p.SubscriberConversion == "" {
			return false
		}
		if !ruleValid(r) || r.Points > p.CreatorDailyPointsCap || seen[r.ID] {
			return false
		}
		seen[r.ID] = true
	}
	return true
}
func socialPolicyLock(ctx context.Context, tx pgx.Tx, tenant, country string, exclusive bool) error {
	sql := `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`
	if exclusive {
		sql = `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`
	}
	_, e := tx.Exec(ctx, sql, "social-policy:"+tenant+":"+country)
	return e
}
func (s *PostgresService) ApplyRewardPolicy(ctx context.Context, a RewardAuthorization, action, target string, raw []byte) error {
	a.Reason = strings.TrimSpace(a.Reason)
	if ctx == nil || !rewardScope(a.TenantID, a.Country) || !rewardUUID(a.RequestedBy) || !rewardUUID(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || utf8.RuneCountInString(a.Reason) < 8 || utf8.RuneCountInString(a.Reason) > 500 || !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,160}$`).MatchString(a.ChangeID) {
		return ErrForbidden
	}
	if action != SetRewardPolicy || !rewardUUID(target) || len(raw) > 65536 {
		return ErrInvalidRequest
	}
	var in CreatorRewardPolicyInput
	if !decodeRewardJSON(raw, &in) || in.ExpectedRevision < 0 {
		return ErrInvalidRequest
	}
	p := CreatorRewardPolicy{ID: target, Revision: in.ExpectedRevision + 1, Enabled: in.Enabled, SubscriberConversion: in.SubscriberConversion, MinimumViewSeconds: in.MinimumViewSeconds, ViewSessionTTLSeconds: in.ViewSessionTTLSeconds, RewardExpirySeconds: in.RewardExpirySeconds, CreatorDailyPointsCap: in.CreatorDailyPointsCap, TelemetryRetentionDays: in.TelemetryRetentionDays, Rules: append([]CreatorRewardRule{}, in.Rules...)}
	sort.Slice(p.Rules, func(i, j int) bool { return p.Rules[i].ID < p.Rules[j].ID })
	if !rewardPolicyValid(p) {
		return ErrInvalidRequest
	}
	if err := s.validateCreatorPolicyLimits(p); err != nil {
		return err
	}
	fp := digest(struct {
		A              RewardAuthorization
		Action, Target string
		Input          CreatorRewardPolicyInput
	}{a, action, target, in})
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = socialPolicyLock(ctx, tx, a.TenantID, a.Country, true); e != nil {
		return e
	}
	var old string
	e = tx.QueryRow(ctx, `SELECT fingerprint FROM configuration.social_reward_policy_commands WHERE change_id=$1`, a.ChangeID).Scan(&old)
	if e == nil {
		if old != fp {
			return ErrConflict
		}
		return nil
	}
	if e != pgx.ErrNoRows {
		return e
	}
	var id string
	var revision int64
	e = tx.QueryRow(ctx, `SELECT policy_id::text,revision FROM configuration.social_reward_policy_heads WHERE tenant_id=$1 AND country=$2`, a.TenantID, a.Country).Scan(&id, &revision)
	if e != nil && e != pgx.ErrNoRows {
		return e
	}
	if revision != in.ExpectedRevision || revision > 0 && id != target {
		return ErrConflict
	}
	// Stable identifiers cannot be recycled for a different metric/source after
	// a policy revision. Existing per-rule claims remain unique forever.
	for _, r := range p.Rules {
		var incompatible bool
		e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.social_reward_policies p CROSS JOIN LATERAL jsonb_array_elements(p.snapshot->'rules') r WHERE p.tenant_id=$1 AND p.country=$2 AND r->>'id'=$3 AND(r->>'source_kind'<>$4 OR r->>'metric'<>$5 OR r->>'unique_actor_threshold'<>$6 OR r->>'points'<>$7))`, a.TenantID, a.Country, r.ID, r.SourceKind, r.Metric, fmt.Sprint(r.UniqueActorThreshold), fmt.Sprint(r.Points)).Scan(&incompatible)
		if e != nil {
			return e
		}
		if incompatible {
			return ErrConflict
		}
	}
	b, _ := json.Marshal(p)
	now := s.Now().Truncate(time.Microsecond)
	if _, e = tx.Exec(ctx, `INSERT INTO configuration.social_reward_policies(id,tenant_id,country,revision,snapshot,change_id,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, target, a.TenantID, a.Country, p.Revision, b, a.ChangeID, now); e != nil {
		return mapSocialError(e)
	}
	if _, e = tx.Exec(ctx, `INSERT INTO configuration.social_reward_policy_heads(tenant_id,country,policy_id,revision) VALUES($1,$2,$3,$4) ON CONFLICT(tenant_id,country) DO UPDATE SET revision=EXCLUDED.revision`, a.TenantID, a.Country, target, p.Revision); e != nil {
		return mapSocialError(e)
	}
	if _, e = tx.Exec(ctx, `INSERT INTO configuration.social_reward_policy_commands(change_id,tenant_id,country,requested_by,approved_by,policy_id,fingerprint,reason,payload,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, target, fp, a.Reason, raw, now); e != nil {
		return mapSocialError(e)
	}
	return mapSocialError(tx.Commit(ctx))
}
