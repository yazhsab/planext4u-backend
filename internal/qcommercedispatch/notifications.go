package qcommercedispatch

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"time"
)

// ProcessCustomerOTPNotifications decrypts only the current revision immediately
// before a scoped downstream handoff. The downstream service must deduplicate ID
// and restrict the notification to CustomerID; nil acknowledges durable accept.
func (s *Service) ProcessCustomerOTPNotifications(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalid
	}
	if s.sink == nil {
		return 0, ErrUnavailable
	}
	processed := 0
	for i := 0; i < limit; i++ {
		token := uuid.NewString()
		now := s.clock().UTC()
		var n CustomerOTPNotification
		var revision int64
		var attempts int
		e := s.pool.QueryRow(ctx, `WITH due AS(SELECT id FROM fulfillment.qcommerce_customer_otp_outbox WHERE completed_at IS NULL AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,id LIMIT 1 FOR UPDATE SKIP LOCKED) UPDATE fulfillment.qcommerce_customer_otp_outbox n SET lease_token=$2,lease_until=$3,attempts=n.attempts+1 FROM due WHERE n.id=due.id RETURNING n.id::text,n.tenant_id::text,n.country,n.customer_id::text,n.task_id::text,n.otp_revision,n.attempts`, now, token, now.Add(time.Minute)).Scan(&n.ID, &n.TenantID, &n.Country, &n.CustomerID, &n.TaskID, &revision, &attempts)
		if e == pgx.ErrNoRows {
			break
		}
		if e != nil {
			return processed, e
		}
		scope := CustomerScope{TenantID: n.TenantID, Country: n.Country, CustomerID: n.CustomerID}
		o, e := loadTaskOTP(ctx, s.pool, scope, n.TaskID)
		outcome := ""
		if e == nil {
			switch {
			case o.Revision != revision || !liveTaskStatus(o.Status):
				outcome = "WITHDRAWN"
			case !s.clock().UTC().Before(o.Expires) || o.Attempts >= 5:
				outcome = "EXPIRED"
			default:
				var code Code
				code, e = s.CustomerOTP(ctx, scope, n.TaskID)
				if e == nil {
					n.OrderID = code.OrderID
					n.Revision = code.Revision
					n.ExpiresAt = code.ExpiresAt
					e = s.sink.SendCustomerDeliveryOTP(ctx, n)
					if e == nil {
						outcome = "ACCEPTED"
					}
				}
			}
		}
		if errors.Is(e, ErrNotFound) || errors.Is(e, ErrForbidden) {
			e = nil
			outcome = "WITHDRAWN"
		}
		if e != nil {
			_, save := s.pool.Exec(ctx, `UPDATE fulfillment.qcommerce_customer_otp_outbox SET next_attempt_at=$1,lease_token=NULL,lease_until=NULL WHERE id=$2 AND lease_token=$3`, s.clock().UTC().Add(time.Second*time.Duration(1<<min(attempts, 8))), n.ID, token)
			if save != nil {
				return processed, save
			}
			return processed, errors.New("customer delivery code notification pending")
		}
		r, e := s.pool.Exec(ctx, `UPDATE fulfillment.qcommerce_customer_otp_outbox SET completed_at=$1,outcome=$2,lease_token=NULL,lease_until=NULL WHERE id=$3 AND lease_token=$4`, s.clock().UTC(), outcome, n.ID, token)
		if e != nil {
			return processed, e
		}
		if r.RowsAffected() != 1 {
			return processed, ErrConflict
		}
		processed++
	}
	return processed, nil
}
