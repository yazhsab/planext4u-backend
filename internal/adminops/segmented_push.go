package adminops

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/notification"
)

const (
	ActionScheduleSegmentedPush = "SCHEDULE_SEGMENTED_PUSH"
	ActionCancelSegmentedPush   = "CANCEL_SEGMENTED_PUSH"
)

func IsSegmentedPush(command Command) bool {
	return command.Domain == DomainSupport &&
		(command.Action == ActionScheduleSegmentedPush || command.Action == ActionCancelSegmentedPush)
}

type SegmentedPushAuthorizer interface {
	AuthorizeSegmentedPush(context.Context, pgx.Tx, Principal, Change) error
}

func (s *PostgresService) EnableSegmentedPush(policy SegmentedPushAuthorizer) error {
	if policy == nil || s.segmentedPushPolicy != nil {
		return ErrInvalidRequest
	}
	s.segmentedPushPolicy = policy
	return nil
}

func validateSegmentedPush(p Principal, c Command) error {
	tenant, err := uuid.Parse(p.TenantID)
	if p.Country != "IN" || err != nil || tenant == uuid.Nil || tenant.String() != p.TenantID {
		return ErrForbidden
	}
	id, err := uuid.Parse(c.TargetID)
	if !IsSegmentedPush(c) || err != nil || id == uuid.Nil || id.String() != c.TargetID {
		return ErrInvalidRequest
	}
	if c.Action == ActionCancelSegmentedPush {
		if len(c.Payload) == 0 && c.Payload != nil {
			return nil
		}
		return ErrInvalidRequest
	}
	if len(c.Payload) != 6 {
		return ErrInvalidRequest
	}
	raw, err := json.Marshal(c.Payload)
	if err != nil {
		return ErrInvalidRequest
	}
	var draft notification.SegmentedPushDraft
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if _, ok := c.Payload["scheduled_at"].(string); !ok || decoder.Decode(&draft) != nil || !draft.Valid() {
		return ErrInvalidRequest
	}
	return nil
}

func (s *PostgresService) approveSegmentedPush(ctx context.Context, p Principal, c Change, finalize func(context.Context, pgx.Tx) error) error {
	if err := validateSegmentedPush(p, c.Command); err != nil {
		return err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ErrExecutionFailed
	}
	defer tx.Rollback(ctx)
	if err := s.segmentedPushPolicy.AuthorizeSegmentedPush(ctx, tx, p, c); err != nil {
		return err
	}
	if err := finalize(ctx, tx); err != nil {
		return err
	}
	var result string
	err = tx.QueryRow(ctx, `SELECT notification.apply_segmented_push($1::text::uuid,$2,$3,$4::text::uuid,$5::text::uuid)`,
		p.TenantID, p.Country, c.ID, c.RequestedBy, p.SubjectID).Scan(&result)
	if err != nil {
		return ErrExecutionFailed
	}
	switch result {
	case "OK":
		if err := tx.Commit(ctx); err != nil {
			return ErrExecutionFailed
		}
		return nil
	case "CONFLICT":
		return ErrRevisionConflict
	case "INVALID":
		return ErrInvalidRequest
	case "FORBIDDEN":
		return ErrForbidden
	default:
		return ErrExecutionFailed
	}
}
