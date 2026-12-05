package fulfillment

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"time"
)

type QCommerceOfferNotification struct {
	ID            string `json:"id"`
	TenantID      string `json:"tenant_id"`
	Country       string `json:"country"`
	RiderID       string `json:"rider_id"`
	TaskID        string `json:"task_id"`
	TaskRevision  int64  `json:"task_revision"`
	FacilityLabel string `json:"facility_label"`
}

// A nil error acknowledges durable downstream acceptance using ID as the
// idempotency key; it does not claim delivery to a physical device.
type QCommerceOfferSink interface {
	SendQCommerceOffer(context.Context, QCommerceOfferNotification) error
}

func (s *PostgresService) ProcessQCommerceOfferNotifications(ctx context.Context, sink QCommerceOfferSink, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	if sink == nil {
		return 0, ErrSourceUnavailable
	}
	processed := 0
	for i := 0; i < limit; i++ {
		token := uuid.NewString()
		now := s.Now()
		var n QCommerceOfferNotification
		var attempts int
		e := s.pool.QueryRow(ctx, `WITH due AS(SELECT id FROM fulfillment.qcommerce_offer_notifications WHERE completed_at IS NULL AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,id LIMIT 1 FOR UPDATE SKIP LOCKED) UPDATE fulfillment.qcommerce_offer_notifications n SET lease_token=$2,lease_until=$3,attempts=n.attempts+1 FROM due WHERE n.id=due.id RETURNING n.id::text,n.tenant_id::text,n.country,n.rider_id::text,n.task_id::text,n.task_revision,n.attempts`, now, token, now.Add(time.Minute)).Scan(&n.ID, &n.TenantID, &n.Country, &n.RiderID, &n.TaskID, &n.TaskRevision, &attempts)
		if e == pgx.ErrNoRows {
			break
		}
		if e != nil {
			return processed, e
		}
		task, e := loadPostgresTask(ctx, s.pool, n.TenantID, n.Country, n.TaskID, false)
		outcome := ""
		if e == nil {
			switch {
			case task.Status != "OFFERED" || task.Revision != n.TaskRevision:
				outcome = "WITHDRAWN"
			case task.OfferExpiresAt == nil || !task.OfferExpiresAt.After(s.Now()):
				outcome = "EXPIRED"
			default:
				actor := Actor{TenantID: n.TenantID, Country: n.Country, Subject: n.RiderID, Roles: []string{"RIDER"}}
				var offered []DeliveryTask
				offered, e = s.Offers(actor)
				if e == nil {
					visible := false
					for _, v := range offered {
						if v.ID == n.TaskID && v.Revision == n.TaskRevision {
							visible = true
						}
					}
					if !visible {
						e = ErrSourceUnavailable
					} else {
						n.FacilityLabel = task.Pickup.Label
						e = sink.SendQCommerceOffer(ctx, n)
						if e == nil {
							outcome = "ACCEPTED"
						}
					}
				}
			}
		}
		if e != nil {
			_, saveErr := s.pool.Exec(ctx, `UPDATE fulfillment.qcommerce_offer_notifications SET next_attempt_at=$1,lease_token=NULL,lease_until=NULL WHERE id=$2 AND lease_token=$3`, s.Now().Add(time.Second*time.Duration(1<<min(attempts, 8))), n.ID, token)
			if saveErr != nil {
				return processed, saveErr
			}
			return processed, errors.New("q-commerce offer notification pending")
		}
		r, e := s.pool.Exec(ctx, `UPDATE fulfillment.qcommerce_offer_notifications SET completed_at=$1,outcome=$2,lease_token=NULL,lease_until=NULL WHERE id=$3 AND lease_token=$4`, s.Now(), outcome, n.ID, token)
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
