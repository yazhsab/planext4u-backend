package adminops

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/notification"
)

const ActionPublishOrderEmailTemplate = "PUBLISH_ORDER_EMAIL_TEMPLATE"

func IsOrderEmailPublication(command Command) bool {
	return command.Domain == DomainSupport && command.Action == ActionPublishOrderEmailTemplate
}

type OrderEmailPublicationAuthorizer interface {
	AuthorizeOrderEmailPublication(context.Context, pgx.Tx, Principal, Change) error
}

func (service *PostgresService) EnableOrderEmailPublication(policy OrderEmailPublicationAuthorizer) error {
	if policy == nil || service.orderEmailPublicationPolicy != nil {
		return ErrInvalidRequest
	}
	service.orderEmailPublicationPolicy = policy
	return nil
}

type orderEmailDraft struct {
	Subject, Body   string
	ExpectedVersion int64
}

func orderEmailPublicationDraft(principal Principal, command Command) (orderEmailDraft, error) {
	id, err := uuid.Parse(principal.TenantID)
	if principal.Country != "IN" || err != nil || id == uuid.Nil || id.String() != principal.TenantID {
		return orderEmailDraft{}, ErrForbidden
	}
	if !IsOrderEmailPublication(command) || command.TargetID != notification.OrderEmailTemplateKey || len(command.Payload) != 3 {
		return orderEmailDraft{}, ErrInvalidRequest
	}
	subject, subjectOK := command.Payload["subject"].(string)
	body, bodyOK := command.Payload["body"].(string)
	raw, err := json.Marshal(command.Payload["expected_active_version"])
	var version *int64
	if !subjectOK || !bodyOK || err != nil || json.Unmarshal(raw, &version) != nil || version == nil ||
		*version < 0 || *version > 1_000_000 || !notification.ValidOrderEmailTemplate(principal.TenantID, subject, body) {
		return orderEmailDraft{}, ErrInvalidRequest
	}
	return orderEmailDraft{Subject: subject, Body: body, ExpectedVersion: *version}, nil
}

func (service *PostgresService) approveOrderEmailPublication(ctx context.Context, principal Principal, value Change, finalize func(context.Context, pgx.Tx) error) error {
	if _, err := orderEmailPublicationDraft(principal, value.Command); err != nil {
		return err
	}
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ErrExecutionFailed
	}
	defer tx.Rollback(ctx)
	if err := service.orderEmailPublicationPolicy.AuthorizeOrderEmailPublication(ctx, tx, principal, value); err != nil {
		return err
	}
	if err := finalize(ctx, tx); err != nil {
		return err
	}
	var result string
	err = tx.QueryRow(ctx, `
		SELECT notification.publish_order_confirmation($1::text::uuid,$2,$3,$4::text::uuid,$5::text::uuid)`,
		principal.TenantID, principal.Country, value.ID, value.RequestedBy, principal.SubjectID).Scan(&result)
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
	case "FORBIDDEN":
		return ErrForbidden
	case "INVALID":
		return ErrInvalidRequest
	default:
		return ErrExecutionFailed
	}
}
