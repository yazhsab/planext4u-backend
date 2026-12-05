package notification

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/yazhsab/planext4u-backend/internal/order"
)

type OrderNotifier struct {
	service         *Service
	templateVersion int64
}

func NewOrderNotifier(service *Service, templateVersion int64) (*OrderNotifier, error) {
	if service == nil || templateVersion < 1 {
		return nil, ErrInvalidRequest
	}
	return &OrderNotifier{service: service, templateVersion: templateVersion}, nil
}

func (notifier *OrderNotifier) Send(ctx context.Context, value order.Notification) error {
	var emailErr, pushErr error
	if value.Country == "IN" && value.Status == order.StatusPlaced && notifier.service.providers[ChannelEmail] != nil {
		emailErr = notifier.queueConfirmation(ctx, value)
	}
	if notifier.service.providers[ChannelPush] != nil {
		pushErr = notifier.sendPush(ctx, value)
	}
	return errors.Join(emailErr, pushErr)
}

func (notifier *OrderNotifier) sendPush(ctx context.Context, value order.Notification) error {
	endpoints, err := notifier.service.DeviceEndpoints(ctx, value.TenantID, value.Country, value.CustomerID)
	if err != nil {
		return err
	}
	for _, endpoint := range endpoints {
		seed := fmt.Sprintf("%s:%d:%s", value.OrderID, value.Revision, endpoint.ID)
		digest := sha256.Sum256([]byte(seed))
		trace := sha256.Sum256([]byte("trace:" + seed))
		span := sha256.Sum256([]byte("span:" + seed))
		delivery, queueErr := notifier.service.Queue(ctx, QueueCommand{
			TenantID: value.TenantID, Country: value.Country, SubjectID: value.CustomerID,
			RecipientRef: endpoint.ID, Channel: ChannelPush, Purpose: PurposeTransactional,
			TemplateKey: "order-status", TemplateVersion: notifier.templateVersion, Locale: endpoint.Locale,
			Variables:      map[string]string{"order_id": value.OrderID, "status": string(value.Status)},
			Data:           map[string]string{"deep_link": "/app/orders/" + value.OrderID},
			IdempotencyKey: "order-notify-" + hex.EncodeToString(digest[:8]),
			CorrelationID:  "order-" + hex.EncodeToString(digest[8:16]),
			CausationID:    value.ID,
			Traceparent:    "00-" + hex.EncodeToString(trace[:16]) + "-" + hex.EncodeToString(span[:8]) + "-01",
		})
		if queueErr != nil {
			err = errors.Join(err, queueErr)
			continue
		}
		if processErr := notifier.service.Process(ctx, value.TenantID, delivery.ID); processErr != nil {
			err = errors.Join(err, processErr)
		}
	}
	return err
}

func (notifier *OrderNotifier) queueConfirmation(ctx context.Context, value order.Notification) error {
	// The verified mailbox is resolved when the worker sends the email.
	seed := "order-email:" + value.TenantID + ":" + value.OrderID
	digest := sha256.Sum256([]byte(seed))
	trace := sha256.Sum256([]byte("trace:" + seed))
	span := sha256.Sum256([]byte("span:" + seed))
	version, err := notifier.service.repository.OrderEmailTemplateVersion(ctx, value.TenantID, notifier.templateVersion)
	if err != nil {
		return ErrAuthorityUnavailable
	}
	_, err = notifier.service.Queue(ctx, QueueCommand{
		TenantID: value.TenantID, Country: value.Country, SubjectID: value.CustomerID,
		RecipientRef: value.CustomerID, Channel: ChannelEmail, Purpose: PurposeTransactional,
		TemplateKey: OrderEmailTemplateKey, TemplateVersion: version, Locale: "en",
		Variables:      map[string]string{"order_id": value.OrderID},
		IdempotencyKey: "order-email-" + hex.EncodeToString(digest[:16]),
		CorrelationID:  "order-" + hex.EncodeToString(digest[16:24]),
		CausationID:    value.ID,
		Traceparent:    "00-" + hex.EncodeToString(trace[:16]) + "-" + hex.EncodeToString(span[:8]) + "-01",
	})
	return err
}
