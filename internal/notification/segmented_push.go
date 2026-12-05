package notification

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const segmentedPushPrefix = "segmented-push-"

type pushDispatchCheckpointKey struct{}
type pushDispatchCheckpoint func(context.Context) error

type SegmentedPushDraft struct {
	AudienceID         string `json:"audience_id"`
	AudienceRevision   int64  `json:"audience_revision"`
	MembershipRevision int64  `json:"membership_revision"`
	Subject            string `json:"subject"`
	Body               string `json:"body"`
	ScheduledAt        string `json:"scheduled_at"`
}

func (d SegmentedPushDraft) Valid() bool {
	if !validBroadcastID(d.AudienceID) || d.AudienceRevision < 1 || d.AudienceRevision > 999_999_999_999_999 ||
		d.MembershipRevision < 1 || d.MembershipRevision > 999_999_999_999_999 ||
		!validPushCopy(d.Subject, 120) || !validPushCopy(d.Body, 500) {
		return false
	}
	if d.ScheduledAt == "" {
		return true
	}
	parsed, err := time.Parse(time.RFC3339, d.ScheduledAt)
	return err == nil && parsed.UTC().Format(time.RFC3339) == d.ScheduledAt
}

func validPushCopy(value string, maxBytes int) bool {
	return strings.TrimSpace(value) != "" && len(value) <= maxBytes && !strings.Contains(value, "{{") &&
		!strings.Contains(value, "}}") && strings.IndexFunc(value, unicode.IsControl) == -1
}

func validBroadcastID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func broadcastTemplateID(key string) string {
	id, ok := strings.CutPrefix(key, segmentedPushPrefix)
	if ok && validBroadcastID(id) {
		return id
	}
	return ""
}

// EnableSegmentedPush is set once before starting the worker. General
// delivery recovery and processing also honor this setting.
func (r *PostgresRepository) EnableSegmentedPush() { r.segmentedPush = true }

// QueueNextSegmentedPush reserves one device for bounded work. A worker that
// dies during the queue or after its commit retries the same stable key.
func (r *PostgresRepository) QueueNextSegmentedPush(ctx context.Context, s *Service) (bool, error) {
	if !r.segmentedPush || s == nil || s.providers[ChannelPush] == nil {
		return false, nil
	}
	var tenant, broadcast, subject, endpoint string
	err := r.pool.QueryRow(ctx, `
        WITH due AS (
            SELECT t.tenant_id,t.broadcast_id,t.endpoint_id
            FROM notification.segmented_push_targets t
            JOIN notification.segmented_push b ON b.tenant_id=t.tenant_id AND b.id=t.broadcast_id
            WHERE t.delivery_id IS NULL AND NOT t.skipped AND t.attempt_after<=clock_timestamp()
                AND b.cancel_change_id IS NULL AND b.due_at<=clock_timestamp() AND b.expires_at>clock_timestamp()
            ORDER BY t.attempt_after,t.tenant_id,t.broadcast_id,t.endpoint_id
            LIMIT 1 FOR UPDATE OF t SKIP LOCKED
        ), leased AS (
            UPDATE notification.segmented_push_targets t SET attempt_after=clock_timestamp()+interval '1 minute'
            FROM due WHERE (t.tenant_id,t.broadcast_id,t.endpoint_id)=(due.tenant_id,due.broadcast_id,due.endpoint_id)
            RETURNING t.tenant_id,t.broadcast_id,t.endpoint_id
        )
        SELECT l.tenant_id::text,l.broadcast_id::text,COALESCE(d.subject_id,''),l.endpoint_id
        FROM leased l LEFT JOIN notification.push_device d ON d.tenant_id=l.tenant_id AND d.id=l.endpoint_id
            AND d.enabled AND d.country='IN'
    `).Scan(&tenant, &broadcast, &subject, &endpoint)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if subject == "" {
		_, err = r.pool.Exec(ctx, `
            UPDATE notification.segmented_push_targets SET skipped=true
            WHERE tenant_id=$1::uuid AND broadcast_id=$2::uuid AND endpoint_id=$3 AND delivery_id IS NULL
        `, tenant, broadcast, endpoint)
		return true, err
	}
	seed := sha256.Sum256([]byte(tenant + ":" + broadcast + ":" + endpoint))
	trace := hex.EncodeToString(seed[:24])
	d, err := s.Queue(ctx, QueueCommand{
		TenantID: tenant, Country: "IN", SubjectID: subject, RecipientRef: endpoint,
		Channel: ChannelPush, Purpose: PurposeMarketing, TemplateKey: segmentedPushPrefix + broadcast, TemplateVersion: 1,
		Locale: "en", Variables: map[string]string{}, IdempotencyKey: "broadcast-" + hex.EncodeToString(seed[:]),
		CorrelationID: "broadcast-" + broadcast, CausationID: broadcast, Traceparent: "00-" + trace[:32] + "-" + trace[32:] + "-01",
	})
	if err != nil {
		return true, err
	}
	_, err = r.pool.Exec(ctx, `
        UPDATE notification.segmented_push_targets SET delivery_id=$4::uuid
        WHERE tenant_id=$1::uuid AND broadcast_id=$2::uuid AND endpoint_id=$3 AND delivery_id IS NULL
    `, tenant, broadcast, endpoint, d.ID)
	return true, err
}

func (r *PostgresRepository) markSegmentedPushDispatch(ctx context.Context, d Delivery, broadcast string) error {
	if !r.segmentedPush || !uuidPattern.MatchString(d.claimToken) || d.Channel != ChannelPush ||
		d.Purpose != PurposeMarketing || d.Country != "IN" {
		return ErrAuthorityUnavailable
	}
	var result string
	err := r.pool.QueryRow(ctx, `
        SELECT notification.mark_segmented_push_dispatch($1::uuid,$2::uuid,$3::uuid,$4::uuid)
    `, d.TenantID, broadcast, d.ID, d.claimToken).Scan(&result)
	if err != nil {
		return ErrAuthorityUnavailable
	}
	switch result {
	case "OK":
		return nil
	case "CANCELLED":
		return &recipientDeniedError{reason: "BROADCAST_CANCELLED_OR_EXPIRED"}
	default:
		return ErrAuthorityUnavailable
	}
}
