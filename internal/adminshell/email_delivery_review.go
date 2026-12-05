package adminshell

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

const EmailDeliveriesPath = "/admin/api/v1/support/email-deliveries"
const emailDeliveriesPage = "/support/email-deliveries"
const emailReviewPageSize = 25
const emailReviewMaxPageSize = 50

var emailReceiptID = regexp.MustCompile(`^msg_[A-Za-z0-9_-]{1,100}$`)

type emailDeliveryReviewAuthority interface {
	AuthorizeEmailDeliveryReview(context.Context, pgx.Tx, adminops.Principal) error
}

type PostgresEmailDeliveryReview struct {
	pool      *pgxpool.Pool
	authority emailDeliveryReviewAuthority
}

func NewPostgresEmailDeliveryReview(pool *pgxpool.Pool, authority emailDeliveryReviewAuthority) (*PostgresEmailDeliveryReview, error) {
	if pool == nil || authority == nil {
		return nil, ErrInvalidRequest
	}
	return &PostgresEmailDeliveryReview{pool: pool, authority: authority}, nil
}

func (review *PostgresEmailDeliveryReview) Ready(ctx context.Context) error {
	var available bool
	err := review.pool.QueryRow(ctx, `
        SELECT COALESCE(
            has_function_privilege(current_user, to_regprocedure('notification.admin_order_email_deliveries(uuid,text,uuid,uuid,text,uuid,integer)'), 'EXECUTE')
            AND has_function_privilege(current_user, to_regprocedure('notification.admin_order_email_receipts(uuid,text,uuid,text,integer)'), 'EXECUTE')
            AND has_function_privilege(current_user, to_regprocedure('notification.admin_order_confirmation_versions(uuid,text,bigint,integer)'), 'EXECUTE')
            AND has_function_privilege(current_user, to_regprocedure('notification.publish_order_confirmation(uuid,text,text,uuid,uuid)'), 'EXECUTE')
            AND NOT has_any_column_privilege(current_user, to_regclass('notification.templates'), 'SELECT')
            AND NOT has_any_column_privilege(current_user, to_regclass('notification.templates'), 'INSERT')
            AND NOT has_any_column_privilege(current_user, to_regclass('notification.deliveries'), 'SELECT')
            AND NOT has_any_column_privilege(current_user, to_regclass('notification.resend_receipts'), 'SELECT'),
            false
        )`).Scan(&available)
	if err != nil {
		return err
	}
	if !available {
		return errors.New("email delivery review schema or grants are unavailable")
	}
	return nil
}

type emailDeliveryReviewItem struct {
	ID              string    `json:"id"`
	Status          string    `json:"status"`
	Reason          *string   `json:"reason,omitempty"`
	ResendMessageID *string   `json:"resend_message_id,omitempty"`
	NeedsReview     bool      `json:"needs_review"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type emailDeliveryReviewPage struct {
	Items      []emailDeliveryReviewItem `json:"items"`
	NextCursor string                    `json:"next_cursor,omitempty"`
}

type emailDeliveryReviewEvent struct {
	ID              string    `json:"id"`
	EventType       string    `json:"event_type"`
	ProjectedStatus string    `json:"projected_status"`
	Disposition     string    `json:"disposition"`
	OccurredAt      time.Time `json:"occurred_at"`
}

type emailDeliveryReviewDetail struct {
	Delivery   emailDeliveryReviewItem    `json:"delivery"`
	Events     []emailDeliveryReviewEvent `json:"events"`
	NextCursor string                     `json:"next_cursor,omitempty"`
}

type emailReviewQuery struct {
	order, delivery, status, cursor *string
	limit                           int
}

func canonicalEmailReviewID(id string) bool {
	value, err := uuid.Parse(id)
	return err == nil && value != uuid.Nil && value.String() == id
}

func parseEmailReviewQuery(raw string, detail bool) (emailReviewQuery, bool) {
	if len(raw) > 512 {
		return emailReviewQuery{}, false
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return emailReviewQuery{}, false
	}
	query := emailReviewQuery{limit: emailReviewPageSize}
	for key, input := range values {
		if len(input) != 1 {
			return emailReviewQuery{}, false
		}
		value := input[0]
		switch key {
		case "limit":
			limit, err := strconv.Atoi(value)
			if err != nil || strconv.Itoa(limit) != value || limit < 1 || limit > emailReviewMaxPageSize {
				return emailReviewQuery{}, false
			}
			query.limit = limit
		case "cursor":
			if detail && !emailReceiptID.MatchString(value) || !detail && !canonicalEmailReviewID(value) {
				return emailReviewQuery{}, false
			}
			query.cursor = &value
		case "status":
			if detail {
				return emailReviewQuery{}, false
			}
			switch value {
			case "QUEUED", "SENDING", "SENT", "DELIVERED", "FAILED", "SUPPRESSED":
				query.status = &value
			default:
				return emailReviewQuery{}, false
			}
		case "order_id", "delivery_id":
			if detail || !canonicalEmailReviewID(value) {
				return emailReviewQuery{}, false
			}
			if key == "order_id" {
				query.order = &value
			} else {
				query.delivery = &value
			}
		default:
			return emailReviewQuery{}, false
		}
	}
	return query, true
}

func (review *PostgresEmailDeliveryReview) begin(ctx context.Context, principal adminops.Principal) (pgx.Tx, error) {
	tx, err := review.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	if err := review.authority.AuthorizeEmailDeliveryReview(ctx, tx, principal); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

func (review *PostgresEmailDeliveryReview) list(ctx context.Context, principal adminops.Principal, query emailReviewQuery) (emailDeliveryReviewPage, error) {
	page := emailDeliveryReviewPage{Items: make([]emailDeliveryReviewItem, 0, query.limit)}
	tx, err := review.begin(ctx, principal)
	if err != nil {
		return page, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `
        SELECT id::text, status, reason, resend_message_id, needs_review, created_at, updated_at
        FROM notification.admin_order_email_deliveries($1::text::uuid,$2,$3::text::uuid,$4::text::uuid,$5,$6::text::uuid,$7)`,
		principal.TenantID, principal.Country, query.order, query.delivery, query.status, query.cursor, query.limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var value emailDeliveryReviewItem
		if err := rows.Scan(&value.ID, &value.Status, &value.Reason, &value.ResendMessageID, &value.NeedsReview, &value.CreatedAt, &value.UpdatedAt); err != nil {
			return page, err
		}
		value.CreatedAt, value.UpdatedAt = value.CreatedAt.UTC(), value.UpdatedAt.UTC()
		page.Items = append(page.Items, value)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Items) > query.limit {
		page.Items = page.Items[:query.limit]
		page.NextCursor = page.Items[query.limit-1].ID
	}
	return page, tx.Commit(ctx)
}

func (review *PostgresEmailDeliveryReview) detail(ctx context.Context, principal adminops.Principal, id string, query emailReviewQuery) (emailDeliveryReviewDetail, error) {
	var detail emailDeliveryReviewDetail
	tx, err := review.begin(ctx, principal)
	if err != nil {
		return detail, err
	}
	defer tx.Rollback(ctx)
	// One statement keeps the projected status and receipt history on the same
	// snapshot while callbacks continue to arrive.
	err = tx.QueryRow(ctx, `
        SELECT d.id::text, d.status, d.reason, d.resend_message_id, d.needs_review, d.created_at, d.updated_at,
            COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY r.occurred_at DESC,r.id DESC)
              FROM notification.admin_order_email_receipts($1::text::uuid,$2,$3::text::uuid,$4,$5) r), '[]'::jsonb)
        FROM notification.admin_order_email_deliveries($1::text::uuid,$2,NULL,$3::text::uuid,NULL,NULL,1) d`,
		principal.TenantID, principal.Country, id, query.cursor, query.limit+1).
		Scan(&detail.Delivery.ID, &detail.Delivery.Status, &detail.Delivery.Reason, &detail.Delivery.ResendMessageID,
			&detail.Delivery.NeedsReview, &detail.Delivery.CreatedAt, &detail.Delivery.UpdatedAt, &detail.Events)
	if err != nil {
		return detail, err
	}
	detail.Delivery.CreatedAt, detail.Delivery.UpdatedAt = detail.Delivery.CreatedAt.UTC(), detail.Delivery.UpdatedAt.UTC()
	for i := range detail.Events {
		detail.Events[i].OccurredAt = detail.Events[i].OccurredAt.UTC()
	}
	if len(detail.Events) > query.limit {
		detail.Events = detail.Events[:query.limit]
		detail.NextCursor = detail.Events[query.limit-1].ID
	}
	return detail, tx.Commit(ctx)
}

func (h *Handler) emailDeliveryReview(reader *PostgresEmailDeliveryReview, detail bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, allowed := h.authorize(w, r, CapabilitySupportManage)
		if !allowed {
			return
		}
		principal := operationPrincipal(session.Principal, capabilities)
		if principal.Country != "IN" {
			writeProblem(w, r, http.StatusNotFound, "EMAIL_DELIVERY_NOT_FOUND", "Email delivery evidence is unavailable in this country.")
			return
		}
		access, _ := policyAccess(r.Context())
		if access.Managed {
			// A binding removed while this request waited cannot turn its
			// effective roles into a legacy grant.
			principal.Roles = nil
		}
		query, valid := parseEmailReviewQuery(r.URL.RawQuery, detail)
		id := r.PathValue("delivery_id")
		if !valid || detail && !canonicalEmailReviewID(id) {
			writeProblem(w, r, http.StatusUnprocessableEntity, "EMAIL_DELIVERY_FILTER_INVALID", "Check the delivery reference, order reference or page filter.")
			return
		}
		var result any
		var err error
		if detail {
			result, err = reader.detail(r.Context(), principal, id, query)
		} else {
			result, err = reader.list(r.Context(), principal, query)
		}
		switch {
		case err == nil:
			writeJSON(w, http.StatusOK, result)
		case errors.Is(err, adminops.ErrForbidden):
			writeProblem(w, r, http.StatusForbidden, "EMAIL_DELIVERY_FORBIDDEN", "Email delivery evidence is unavailable to this administrator.")
		case errors.Is(err, pgx.ErrNoRows):
			writeProblem(w, r, http.StatusNotFound, "EMAIL_DELIVERY_NOT_FOUND", "The email delivery is unavailable in this scope.")
		default:
			writeProblem(w, r, http.StatusServiceUnavailable, "EMAIL_DELIVERY_UNAVAILABLE", "Email delivery evidence could not be loaded. Try again.")
		}
	}
}
