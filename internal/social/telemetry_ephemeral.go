package social

import (
	"context"
	"strings"

	"github.com/google/uuid"
)

type EphemeralInteractionRequest struct {
	Metric  string `json:"metric"`
	Channel string `json:"channel,omitempty"`
	Body    string `json:"body,omitempty"`
}
type EphemeralInteraction struct {
	ID       string `json:"id"`
	Metric   string `json:"metric"`
	SourceID string `json:"source_id"`
}

func (s *PostgresService) RecordEphemeralInteraction(ctx context.Context, a Actor, key, id string, in EphemeralInteractionRequest) (EphemeralInteraction, bool, error) {
	var out EphemeralInteraction
	if !validKey(key) || !rewardUUID(id) || in.Metric != MetricLike && in.Metric != MetricShare && in.Metric != MetricComment {
		return out, false, ErrInvalidRequest
	}
	in.Body = strings.TrimSpace(in.Body)
	if in.Metric == MetricComment && (len([]rune(in.Body)) < 1 || len([]rune(in.Body)) > 1000) || in.Metric != MetricComment && in.Body != "" || in.Metric == MetricShare && !validShareChannel(in.Channel) || in.Metric != MetricShare && in.Channel != "" {
		return out, false, ErrInvalidRequest
	}
	tx, e := s.telemetryBegin(ctx, a)
	if e != nil {
		return out, false, e
	}
	defer tx.Rollback(ctx)
	if e = socialCommandLock(ctx, tx, a, "ephemeral-interaction:"+id, key); e != nil {
		return out, false, e
	}
	fp := digest(in)
	if found, e := s.loadSocialReplay(ctx, tx, a, "ephemeral-interaction:"+id, key, fp, &out); e != nil {
		return out, false, e
	} else if found {
		return out, true, nil
	}
	content, e := s.loadSocialEphemeral(ctx, tx, a, id)
	if e != nil {
		return out, false, e
	}
	now, e := telemetryNow(ctx, tx, s.Now())
	if e != nil {
		return out, false, e
	}
	out = EphemeralInteraction{ID: uuid.NewString(), Metric: in.Metric, SourceID: id}
	if in.Metric == MetricComment {
		_, e = tx.Exec(ctx, `INSERT INTO social.ephemeral_comments(id,tenant_id,country,content_id,actor_id,body,status,created_at)VALUES($1,$2,$3,$4,$5,$6,'PUBLISHED',$7)`, out.ID, a.TenantID, a.Country, id, a.Subject, in.Body, now)
	} else {
		_, e = tx.Exec(ctx, `INSERT INTO social.ephemeral_engagements(tenant_id,country,content_id,actor_id,kind,channel,created_at)VALUES($1,$2,$3,$4,$5,$6,$7)ON CONFLICT DO NOTHING`, a.TenantID, a.Country, id, a.Subject, in.Metric, in.Channel, now)
	}
	if e != nil {
		return out, false, e
	}
	if e = s.recordCanonicalTelemetry(ctx, tx, a, content.Kind, id, in.Metric, out.ID); e != nil {
		return out, false, e
	}
	if e = storeSocialReplay(ctx, tx, a, "ephemeral-interaction:"+id, key, fp, out, now); e != nil {
		return out, false, e
	}
	return out, false, tx.Commit(ctx)
}
