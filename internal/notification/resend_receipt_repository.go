package notification

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (repository *PostgresRepository) MarkResendDispatch(ctx context.Context, value Delivery, sender string) (string, error) {
	digest := resendSenderDigest(sender)
	if value.Country != "IN" || digest == "" || !uuidPattern.MatchString(value.claimToken) {
		return "", ErrInvalidRequest
	}
	var reference string
	err := repository.pool.QueryRow(ctx, `
		UPDATE notification.deliveries
		SET email_dispatched_at = clock_timestamp(),
		    resend_reference = COALESCE(resend_reference, gen_random_uuid()),
		    resend_sender_sha256 = $5
		WHERE tenant_id = $1 AND id = $2 AND claim_token = $3::uuid AND subject_id = $4
		    AND country = 'IN' AND channel = 'EMAIL' AND status = 'SENDING'
		    AND email_dispatched_at IS NULL AND claim_until > clock_timestamp()
		RETURNING resend_reference::text`, value.TenantID, value.ID, value.claimToken, value.SubjectID, digest).Scan(&reference)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConflict
	}
	return reference, err
}

func (repository *PostgresRepository) recordResendReceipt(ctx context.Context, event resendReceipt) error {
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var id, tenant, digest string
	var status DeliveryStatus
	var messageID, lastCode *string
	var dispatched time.Time
	err = tx.QueryRow(ctx, `
		SELECT id::text, tenant_id::text, status, provider_message_id, last_error_code, email_dispatched_at, resend_sender_sha256
		FROM notification.deliveries
		WHERE resend_reference = $1::uuid AND email_dispatched_at IS NOT NULL
		    AND channel = 'EMAIL' AND country = 'IN'
		FOR UPDATE`, event.Reference).Scan(&id, &tenant, &status, &messageID, &lastCode, &dispatched, &digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if event.SenderDigest != digest || event.MessageCreatedAt.Before(dispatched.Add(-resendWebhookWindow)) {
		return nil
	}
	if messageID != nil && *messageID != event.MessageID {
		return errResendReceiptConflict
	}
	disposition := resendReceiptDisposition(status, lastCode, event)
	inserted, err := tx.Exec(ctx, `
		INSERT INTO notification.resend_receipts(event_id, delivery_id, tenant_id, provider_message_id,
		    event_type, projected_status, disposition, occurred_at, message_created_at)
		VALUES($1,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7,$8,$9)
		ON CONFLICT(event_id) DO NOTHING`, event.EventID, id, tenant, event.MessageID, event.Type,
		event.Status, disposition, event.OccurredAt, event.MessageCreatedAt)
	if err != nil {
		return err
	}
	if inserted.RowsAffected() == 0 {
		var exact bool
		err := tx.QueryRow(ctx, `
			SELECT delivery_id=$2::uuid AND tenant_id=$3::uuid AND provider_message_id=$4::uuid
			    AND event_type=$5 AND projected_status=$6 AND occurred_at=$7 AND message_created_at=$8
			FROM notification.resend_receipts WHERE event_id=$1`, event.EventID, id, tenant, event.MessageID,
			event.Type, event.Status, event.OccurredAt, event.MessageCreatedAt).Scan(&exact)
		if err != nil {
			return err
		}
		if !exact {
			return errResendReceiptConflict
		}
		return tx.Commit(ctx)
	}
	if disposition == "APPLIED" {
		if _, err := tx.Exec(ctx, `
			UPDATE notification.deliveries
			SET status=$3, provider_message_id=$4, last_error_code=$5,
			    updated_at=GREATEST(updated_at,$6), claim_until=NULL, claim_token=NULL
			WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenant, id, event.Status, event.MessageID,
			nullableNotificationString(event.Code), event.OccurredAt); err != nil {
			if notificationConflict(err) {
				return errResendReceiptConflict
			}
			return err
		}
	}
	return tx.Commit(ctx)
}

func resendReceiptDisposition(status DeliveryStatus, lastCode *string, event resendReceipt) string {
	switch status {
	case DeliverySending:
		return "APPLIED"
	case DeliverySent:
		if event.Status != DeliverySent {
			return "APPLIED"
		}
	case DeliveryDelivered:
		if event.Status == DeliveryFailed {
			return "CONFLICT"
		}
	case DeliveryFailed:
		if lastCode != nil {
			switch *lastCode {
			case "PROVIDER_RESULT_UNKNOWN", "PROVIDER_INVALID_RESPONSE":
				return "APPLIED"
			}
			if strings.HasPrefix(*lastCode, "RESEND_") &&
				(event.Status == DeliveryDelivered || event.Status == DeliveryFailed && event.Code != *lastCode) {
				return "CONFLICT"
			}
		}
	}
	return "RECORDED"
}
