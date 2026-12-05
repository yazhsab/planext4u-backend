package notification

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/messaging"
)

type Provider interface {
	Send(context.Context, ProviderMessage) (ProviderReceipt, error)
}

func (service *Service) RegisterDevice(ctx context.Context, tenantID, country, subjectID, deviceID string, platform DevicePlatform, locale, token string) (DeviceEndpoint, error) {
	token = strings.TrimSpace(token)
	if !uuidPattern.MatchString(tenantID) || !regexp.MustCompile(`^[A-Z]{2}$`).MatchString(country) || !safeID(subjectID) || !safeID(deviceID) || (platform != DeviceAndroid && platform != DeviceIOS) || !regexp.MustCompile(`^[a-z]{2}(-[A-Z]{2})?$`).MatchString(locale) || len(token) < 20 || len(token) > 4096 || !regexp.MustCompile(`^[A-Za-z0-9_:\-]+$`).MatchString(token) {
		return DeviceEndpoint{}, ErrInvalidRequest
	}
	digest := sha256.Sum256([]byte(tenantID + "\x00" + subjectID + "\x00" + deviceID))
	id := hex.EncodeToString(digest[:16])
	now := service.clock().UTC()
	value := DeviceEndpoint{ID: id, TenantID: tenantID, Country: country, SubjectID: subjectID, DeviceReference: "device-" + hex.EncodeToString(digest[16:24]), Platform: platform, Locale: locale, Enabled: true, UpdatedAt: now, Token: token}
	if err := service.repository.SaveDevice(ctx, value); err != nil {
		return DeviceEndpoint{}, err
	}
	return value, nil
}

func (service *Service) UnregisterDevice(ctx context.Context, tenantID, subjectID, deviceID string) (DeviceEndpoint, error) {
	if !uuidPattern.MatchString(tenantID) || !safeID(subjectID) || !safeID(deviceID) {
		return DeviceEndpoint{}, ErrInvalidRequest
	}
	digest := sha256.Sum256([]byte(tenantID + "\x00" + subjectID + "\x00" + deviceID))
	id := hex.EncodeToString(digest[:16])
	value, err := service.repository.Device(ctx, tenantID, id)
	if err != nil || value.SubjectID != subjectID {
		return DeviceEndpoint{}, ErrNotFound
	}
	value.Enabled = false
	value.Token = ""
	value.UpdatedAt = service.clock().UTC()
	if err = service.repository.SaveDevice(ctx, value); err != nil {
		return DeviceEndpoint{}, err
	}
	return value, nil
}

func (service *Service) DeviceEndpoints(ctx context.Context, tenantID, country, subjectID string) ([]DeviceEndpoint, error) {
	if !uuidPattern.MatchString(tenantID) || !regexp.MustCompile(`^[A-Z]{2}$`).MatchString(country) || !safeID(subjectID) {
		return nil, ErrInvalidRequest
	}
	return service.repository.Devices(ctx, tenantID, country, subjectID)
}

type Service struct {
	participantGate    participantGateState
	contactabilityGate contactabilityGateState
	repository         Repository
	providers          map[Channel]Provider
	clock              func() time.Time
}

func NewService(repository Repository, providers map[Channel]Provider, clock func() time.Time) (*Service, error) {
	if repository == nil || providers == nil || clock == nil {
		return nil, errors.New("invalid notification service")
	}
	return &Service{repository: repository, providers: providers, clock: clock}, nil
}

// Preference returns the subject's persisted preference. A first read creates
// the effective default so clients always receive a version they can use for
// optimistic concurrency. Transactional and security messages retain their
// existing opt-out semantics; marketing remains disabled until explicitly
// enabled and backed by consent.
func (service *Service) Preference(ctx context.Context, tenantID, subjectID string, purpose Purpose, channel Channel) (Preference, error) {
	if !uuidPattern.MatchString(tenantID) || !safeID(subjectID) || !validPurpose(purpose) || !validChannel(channel) {
		return Preference{}, ErrInvalidRequest
	}
	preference, exists, err := service.repository.Preference(ctx, tenantID, subjectID, purpose, channel)
	if err != nil {
		return Preference{}, err
	}
	if exists {
		return preference, nil
	}
	preference = Preference{
		TenantID:  tenantID,
		SubjectID: subjectID,
		Purpose:   purpose,
		Channel:   channel,
		Enabled:   purpose != PurposeMarketing,
		Version:   1,
		UpdatedAt: service.clock().UTC(),
	}
	if err = service.repository.SavePreference(ctx, preference, 0); err == nil {
		return preference, nil
	}
	if !errors.Is(err, ErrConflict) {
		return Preference{}, err
	}
	// A concurrent first read may have initialized the same preference. Return
	// that winning value rather than leaking an avoidable conflict to callers.
	preference, exists, err = service.repository.Preference(ctx, tenantID, subjectID, purpose, channel)
	if err != nil {
		return Preference{}, err
	}
	if !exists {
		return Preference{}, ErrConflict
	}
	return preference, nil
}

func (service *Service) UpdatePreference(ctx context.Context, tenantID, subjectID string, purpose Purpose, channel Channel, enabled bool, expectedVersion int64) (Preference, error) {
	if !uuidPattern.MatchString(tenantID) || !safeID(subjectID) || !validPurpose(purpose) || purpose == PurposeSecurity || !validChannel(channel) || expectedVersion < 0 {
		return Preference{}, ErrInvalidRequest
	}
	preference := Preference{TenantID: tenantID, SubjectID: subjectID, Purpose: purpose, Channel: channel, Enabled: enabled, Version: expectedVersion + 1, UpdatedAt: service.clock().UTC()}
	if err := service.repository.SavePreference(ctx, preference, expectedVersion); err != nil {
		return Preference{}, err
	}
	return preference, nil
}

func (service *Service) PublishTemplate(ctx context.Context, template Template) (Template, error) {
	if !validTemplate(template) {
		return Template{}, ErrInvalidRequest
	}
	now := service.clock().UTC()
	template.Status, template.PublishedAt = TemplatePublished, &now
	if err := service.repository.PublishTemplate(ctx, template); err != nil {
		return Template{}, err
	}
	return template, nil
}

func (service *Service) Queue(ctx context.Context, command QueueCommand) (Delivery, error) {
	if !validCommand(command) {
		return Delivery{}, ErrInvalidRequest
	}
	template, err := service.repository.Template(ctx, command.TenantID, command.Country, command.TemplateKey, command.TemplateVersion, command.Locale, command.Channel)
	if err != nil || template.Status != TemplatePublished {
		return Delivery{}, ErrNotFound
	}
	subject, body, err := render(template, command.Variables)
	if err != nil {
		return Delivery{}, err
	}
	now := service.clock().UTC()
	delivery := Delivery{ID: newUUID(), TenantID: command.TenantID, Country: command.Country, SubjectID: command.SubjectID, RecipientRef: command.RecipientRef,
		Channel: command.Channel, Purpose: command.Purpose, TemplateKey: command.TemplateKey, TemplateVersion: template.Version, Locale: template.Locale,
		RenderedSubject: subject, RenderedBody: body, Data: cloneStringMap(command.Data), Status: DeliveryQueued, CreatedAt: now, UpdatedAt: now}
	message := messaging.Message{ID: newUUID(), TenantID: command.TenantID, Country: command.Country, Producer: "notification-service",
		EventType: "planext4u.notification.delivery.requested.v1", SchemaVersion: 1, AggregateType: "notification-delivery", AggregateID: delivery.ID,
		AggregateVersion: 1, CorrelationID: command.CorrelationID, CausationID: command.CausationID, Traceparent: command.Traceparent,
		Classification: "CONFIDENTIAL", OccurredAt: now, Data: map[string]any{"delivery_id": delivery.ID, "channel": string(delivery.Channel)}}
	var stored Delivery
	denial, err := service.withRecipient(ctx, command.Purpose, command.TenantID, command.Country, command.SubjectID, func(ctx context.Context, check RecipientCheck) error {
		allowed, reason, e := service.allowed(ctx, command)
		if e != nil {
			return ErrAuthorityUnavailable
		}
		if !allowed {
			delivery.Status, delivery.SuppressionReason = DeliverySuppressed, reason
		}
		currentReason, e := check(ctx)
		if e != nil {
			return ErrAuthorityUnavailable
		}
		if currentReason != "" {
			delivery.Status, delivery.SuppressionReason = DeliverySuppressed, currentReason
		}
		stored, _, e = service.repository.Queue(ctx, delivery, message, command.IdempotencyKey)
		return e
	})
	if err != nil {
		return Delivery{}, err
	}
	if denial != "" {
		delivery.Status, delivery.SuppressionReason = DeliverySuppressed, denial
		stored, _, err = service.repository.Queue(ctx, delivery, message, command.IdempotencyKey)
	}
	return stored, err
}

func (service *Service) Process(ctx context.Context, tenantID, deliveryID string) error {
	delivery, claimed, err := service.repository.ClaimDelivery(ctx, tenantID, deliveryID, service.clock().UTC())
	if err != nil {
		return err
	}
	if delivery.Status == DeliverySent || delivery.Status == DeliveryDelivered || delivery.Status == DeliverySuppressed {
		return nil
	}
	if !claimed {
		return ErrConflict
	}
	entered := false
	denial, gateErr := service.withRecipient(ctx, delivery.Purpose, delivery.TenantID, delivery.Country, delivery.SubjectID, func(ctx context.Context, check RecipientCheck) error {
		entered = true
		allowed, reason, e := service.allowed(ctx, QueueCommand{TenantID: delivery.TenantID, Country: delivery.Country, SubjectID: delivery.SubjectID, Purpose: delivery.Purpose, Channel: delivery.Channel})
		if e != nil {
			delivery.Status, delivery.LastErrorCode, delivery.UpdatedAt = DeliveryQueued, "NOTIFICATION_AUTHORITY_UNAVAILABLE", service.clock().UTC()
			if updateErr := service.repository.UpdateDelivery(ctx, delivery); updateErr != nil {
				return updateErr
			}
			return ErrAuthorityUnavailable
		}
		if !allowed {
			delivery.Status, delivery.SuppressionReason, delivery.UpdatedAt = DeliverySuppressed, reason, service.clock().UTC()
			return service.repository.UpdateDelivery(ctx, delivery)
		}
		currentReason, e := check(ctx)
		if e != nil {
			delivery.Status, delivery.LastErrorCode, delivery.UpdatedAt = DeliveryQueued, "CONTACTABILITY_AUTHORITY_UNAVAILABLE", service.clock().UTC()
			if updateErr := service.repository.UpdateDelivery(ctx, delivery); updateErr != nil {
				return updateErr
			}
			return ErrAuthorityUnavailable
		}
		if currentReason != "" {
			delivery.Status, delivery.SuppressionReason, delivery.UpdatedAt = DeliverySuppressed, currentReason, service.clock().UTC()
			return service.repository.UpdateDelivery(ctx, delivery)
		}
		return service.sendClaimed(ctx, delivery)
	})
	if denial != "" && gateErr == nil {
		delivery.Status, delivery.SuppressionReason, delivery.UpdatedAt = DeliverySuppressed, denial, service.clock().UTC()
		return service.repository.UpdateDelivery(ctx, delivery)
	}
	if gateErr != nil && !entered {
		delivery.Status, delivery.LastErrorCode, delivery.UpdatedAt = DeliveryQueued, "NOTIFICATION_AUTHORITY_UNAVAILABLE", service.clock().UTC()
		if e := service.repository.UpdateDelivery(ctx, delivery); e != nil {
			return e
		}
		return ErrAuthorityUnavailable
	}
	return gateErr
}

func (service *Service) sendClaimed(ctx context.Context, delivery Delivery) error {
	provider := service.providers[delivery.Channel]
	if provider == nil {
		delivery.Status, delivery.LastErrorCode, delivery.UpdatedAt = DeliveryFailed, "PROVIDER_NOT_CONFIGURED", service.clock().UTC()
		_ = service.repository.UpdateDelivery(ctx, delivery)
		return ErrInvalidRequest
	}
	message := ProviderMessage{DeliveryID: delivery.ID, TenantID: delivery.TenantID,
		RecipientRef: delivery.RecipientRef, Subject: delivery.RenderedSubject,
		Body: delivery.RenderedBody, Data: cloneStringMap(delivery.Data)}
	receipt, sendErr := service.dispatch(ctx, delivery, provider, message)
	if sendErr != nil {
		denied := &recipientDeniedError{}
		if errors.As(sendErr, &denied) {
			delivery.Status, delivery.SuppressionReason, delivery.UpdatedAt = DeliverySuppressed, denied.reason, service.clock().UTC()
			return service.repository.UpdateDelivery(ctx, delivery)
		}
		if errors.Is(sendErr, ErrAuthorityUnavailable) {
			delivery.Status, delivery.LastErrorCode, delivery.UpdatedAt = DeliveryQueued, "CONTACTABILITY_AUTHORITY_UNAVAILABLE", service.clock().UTC()
			if err := service.repository.UpdateDelivery(ctx, delivery); err != nil {
				return err
			}
			return ErrAuthorityUnavailable
		}
		providerErr := &ProviderError{}
		if errors.As(sendErr, &providerErr) {
			delivery.LastErrorCode = safeErrorCode(providerErr.Code)
			if providerErr.Retryable {
				delivery.Status, delivery.UpdatedAt = DeliveryQueued, service.clock().UTC()
				if err := service.repository.UpdateDelivery(ctx, delivery); err != nil {
					return err
				}
				return ErrProviderRetryable
			}
		} else {
			delivery.LastErrorCode = "PROVIDER_FAILED"
		}
		delivery.Status, delivery.UpdatedAt = DeliveryFailed, service.clock().UTC()
		return service.repository.UpdateDelivery(ctx, delivery)
	}
	if receipt.Status != DeliverySent && receipt.Status != DeliveryDelivered {
		return ErrInvalidRequest
	}
	delivery.Status, delivery.ProviderMessageID, delivery.LastErrorCode, delivery.UpdatedAt = receipt.Status, receipt.ProviderMessageID, "", service.clock().UTC()
	err := service.repository.UpdateDelivery(ctx, delivery)
	if delivery.Channel == ChannelEmail && errors.Is(err, ErrConflict) {
		// A signed provider event may complete the claim before the HTTP
		// response. Preserve its stronger outcome for this exact message.
		current, readErr := service.repository.Delivery(ctx, delivery.TenantID, delivery.ID)
		if readErr == nil && current.ProviderMessageID == delivery.ProviderMessageID &&
			(current.Status == DeliverySent || current.Status == DeliveryDelivered ||
				current.Status == DeliveryFailed && strings.HasPrefix(current.LastErrorCode, "RESEND_")) {
			return nil
		}
	}
	return err
}

// Verified email adapters checkpoint after recipient resolution and right before
// the provider call. Other email adapters conservatively checkpoint on entry.
type emailDispatchCheckpoint func(context.Context, string) (string, error)

type checkpointedEmailProvider interface {
	sendEmail(context.Context, ProviderMessage, emailDispatchCheckpoint) (ProviderReceipt, error)
}

func (service *Service) dispatch(ctx context.Context, delivery Delivery, provider Provider, message ProviderMessage) (ProviderReceipt, error) {
	eligibility := RecipientCheck(func(ctx context.Context) (string, error) {
		_, reason, err := service.allowed(ctx, QueueCommand{TenantID: delivery.TenantID, Country: delivery.Country,
			SubjectID: delivery.SubjectID, Purpose: delivery.Purpose, Channel: delivery.Channel})
		return reason, err
	})
	if delivery.Channel != ChannelEmail {
		if delivery.Purpose == PurposeMarketing {
			ctx = context.WithValue(ctx, providerEligibilityContextKey{}, eligibility)
		}
		if broadcast := broadcastTemplateID(delivery.TemplateKey); broadcast != "" {
			repository, ok := service.repository.(*PostgresRepository)
			_, fcm := provider.(*FCMProvider)
			if !ok || !fcm {
				return ProviderReceipt{}, ErrAuthorityUnavailable
			}
			checkpoint := pushDispatchCheckpoint(func(ctx context.Context) error {
				return repository.markSegmentedPushDispatch(ctx, delivery, broadcast)
			})
			ctx = context.WithValue(ctx, pushDispatchCheckpointKey{}, checkpoint)
		}
		return provider.Send(ctx, message)
	}
	checkpoint := func(ctx context.Context, resendSender string) (string, error) {
		reason, err := eligibility(ctx)
		if err != nil {
			return "", ErrAuthorityUnavailable
		}
		if reason != "" {
			return "", &recipientDeniedError{reason: reason}
		}
		if resendSender != "" {
			reference, err := service.repository.MarkResendDispatch(ctx, delivery, resendSender)
			if err != nil {
				return "", ErrAuthorityUnavailable
			}
			return reference, nil
		}
		if err := service.repository.MarkEmailDispatch(ctx, delivery); err != nil {
			return "", ErrAuthorityUnavailable
		}
		return "", nil
	}
	if sender, ok := provider.(checkpointedEmailProvider); ok {
		return sender.sendEmail(ctx, message, checkpoint)
	}
	if _, err := checkpoint(ctx, ""); err != nil {
		return ProviderReceipt{}, err
	}
	return provider.Send(ctx, message)
}

func (service *Service) RecordReceipt(ctx context.Context, tenantID, deliveryID string, receipt ProviderReceipt) (bool, error) {
	if !uuidPattern.MatchString(tenantID) || !uuidPattern.MatchString(deliveryID) || !safeID(receipt.ReceiptID) || !safeID(receipt.ProviderMessageID) ||
		(receipt.Status != DeliveryDelivered && receipt.Status != DeliveryFailed) || receipt.OccurredAt.IsZero() || (receipt.Status == DeliveryFailed && !safeID(receipt.ErrorCode)) {
		return false, ErrInvalidRequest
	}
	return service.repository.RecordReceipt(ctx, tenantID, deliveryID, receipt)
}

func (service *Service) allowed(ctx context.Context, command QueueCommand) (bool, string, error) {
	if command.Purpose == PurposeSecurity {
		return true, "", nil
	}
	preference, exists, err := service.repository.Preference(ctx, command.TenantID, command.SubjectID, command.Purpose, command.Channel)
	if err != nil {
		return false, "", err
	}
	if command.Purpose == PurposeMarketing {
		granted, consentErr := service.repository.MarketingConsent(ctx, command.TenantID, command.Country, command.SubjectID)
		if consentErr != nil {
			return false, "", consentErr
		}
		if !granted {
			return false, "CONSENT_NOT_GRANTED", nil
		}
		if !exists || !preference.Enabled {
			return false, "PREFERENCE_DISABLED", nil
		}
		return true, "", nil
	}
	if exists && !preference.Enabled {
		return false, "PREFERENCE_DISABLED", nil
	}
	return true, "", nil
}

func render(template Template, values map[string]string) (string, string, error) {
	if len(values) != len(template.Variables) {
		return "", "", ErrInvalidRequest
	}
	subject, body := template.Subject, template.Body
	for _, name := range template.Variables {
		value, exists := values[name]
		if !exists || len(value) > 2_000 || strings.ContainsAny(value, "\x00") {
			return "", "", ErrInvalidRequest
		}
		subject = strings.ReplaceAll(subject, "{{"+name+"}}", value)
		body = strings.ReplaceAll(body, "{{"+name+"}}", value)
	}
	if placeholderPattern.MatchString(subject) || placeholderPattern.MatchString(body) || strings.ContainsAny(subject, "\r\n") || len(subject) > 240 || len(body) > 32_000 {
		return "", "", ErrInvalidRequest
	}
	return subject, body, nil
}

func validCommand(command QueueCommand) bool {
	if !uuidPattern.MatchString(command.TenantID) || !regexp.MustCompile(`^[A-Z]{2}$`).MatchString(command.Country) || !safeID(command.SubjectID) || !safeID(command.RecipientRef) ||
		!validChannel(command.Channel) || !validPurpose(command.Purpose) || !safeID(command.TemplateKey) || command.TemplateVersion < 1 || command.TemplateVersion > 1_000_000 ||
		!regexp.MustCompile(`^[a-z]{2}(-[A-Z]{2})?$`).MatchString(command.Locale) || !safeID(command.IdempotencyKey) || !safeID(command.CorrelationID) || !safeID(command.CausationID) ||
		!regexp.MustCompile(`^00-[a-f0-9]{32}-[a-f0-9]{16}-[0-9a-f]{2}$`).MatchString(command.Traceparent) || command.Variables == nil {
		return false
	}
	if len(command.Data) > 20 {
		return false
	}
	for key, value := range command.Data {
		if !regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`).MatchString(key) || len(value) > 2000 || strings.ContainsRune(value, '\x00') {
			return false
		}
	}
	return true
}

func cloneStringMap(value map[string]string) map[string]string {
	if value == nil {
		return map[string]string{}
	}
	result := make(map[string]string, len(value))
	for key, item := range value {
		result[key] = item
	}
	return result
}

func validTemplate(template Template) bool {
	if !uuidPattern.MatchString(template.TenantID) || !regexp.MustCompile(`^[A-Z]{2}$`).MatchString(template.Country) || !safeID(template.Key) ||
		template.Version < 1 || template.Version > 1_000_000 || !regexp.MustCompile(`^[a-z]{2}(-[A-Z]{2})?$`).MatchString(template.Locale) ||
		!validChannel(template.Channel) || (template.Status != "" && template.Status != TemplateDraft) || template.PublishedAt != nil || len(template.Subject) > 240 || len(template.Body) == 0 || len(template.Body) > 32_000 || strings.ContainsAny(template.Subject, "\r\n") {
		return false
	}
	allowed := make(map[string]bool, len(template.Variables))
	for _, variable := range template.Variables {
		if !regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`).MatchString(variable) || allowed[variable] {
			return false
		}
		allowed[variable] = true
	}
	content := template.Subject + "\n" + template.Body
	for _, match := range placeholderPattern.FindAllString(content, -1) {
		if !allowed[strings.TrimSuffix(strings.TrimPrefix(match, "{{"), "}}")] {
			return false
		}
	}
	withoutPlaceholders := placeholderPattern.ReplaceAllString(content, "")
	if strings.Contains(withoutPlaceholders, "{{") || strings.Contains(withoutPlaceholders, "}}") {
		return false
	}
	for variable := range allowed {
		if !strings.Contains(content, "{{"+variable+"}}") {
			return false
		}
	}
	return true
}

func validChannel(value Channel) bool {
	return value == ChannelEmail || value == ChannelPush || value == ChannelWhatsApp || value == ChannelInApp
}
func validPurpose(value Purpose) bool {
	return value == PurposeSecurity || value == PurposeTransactional || value == PurposeMarketing
}

func safeErrorCode(value string) string {
	if safeID(value) {
		return value
	}
	return "PROVIDER_FAILED"
}

func newUUID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		panic(fmt.Sprintf("secure random source unavailable: %v", err))
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(value[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}

var (
	uuidPattern        = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[1-5][a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
	safeIDPattern      = regexp.MustCompile(`^[A-Za-z0-9._:@+-]{1,256}$`)
	placeholderPattern = regexp.MustCompile(`\{\{[A-Za-z][A-Za-z0-9_]{0,63}\}\}`)
)

func safeID(value string) bool { return safeIDPattern.MatchString(value) }
