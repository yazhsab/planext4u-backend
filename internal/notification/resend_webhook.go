package notification

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	ResendWebhookPath   = "/v1/provider/notification-receipts/resend"
	resendDispatchTag   = "p4u_dispatch"
	resendWebhookWindow = 5 * time.Minute
	resendWebhookLimit  = 128 << 10
)

var resendEventIDPattern = regexp.MustCompile(`^msg_[A-Za-z0-9_-]{1,100}$`)
var errResendReceiptConflict = errors.New("Resend receipt conflicts with established delivery evidence")

type resendReceipt struct {
	EventID, Reference, MessageID, Type, SenderDigest string
	OccurredAt, MessageCreatedAt                      time.Time
	Status                                            DeliveryStatus
	Code                                              string
}

func canonicalResendMessageID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.Variant() == uuid.RFC4122 && id.String() == value
}

func resendSenderDigest(sender string) string {
	if len(sender) > 512 || strings.ContainsAny(sender, "\r\n\x00") {
		return ""
	}
	address, err := mail.ParseAddress(sender)
	if err != nil || !plainMailbox(address.Address) {
		return ""
	}
	hash := sha256.Sum256([]byte(strings.ToLower(address.Address)))
	return hex.EncodeToString(hash[:])
}

func NewResendWebhookHandler(repository *PostgresRepository, secret string, clock func() time.Time) (http.Handler, error) {
	if repository == nil {
		return nil, ErrInvalidRequest
	}
	return newResendWebhookHandler(repository.recordResendReceipt, secret, clock)
}

func newResendWebhookHandler(record func(context.Context, resendReceipt) error, secret string, clock func() time.Time) (http.Handler, error) {
	if record == nil || clock == nil || !strings.HasPrefix(secret, "whsec_") || len(secret) > 128 {
		return nil, ErrInvalidRequest
	}
	key, err := base64.StdEncoding.Strict().DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil || len(key) < 16 || len(key) > 64 || secret != "whsec_"+base64.StdEncoding.EncodeToString(key) {
		return nil, ErrInvalidRequest
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost || r.URL.Path != ResendWebhookPath {
			writeNotificationProblem(w, http.StatusNotFound, "RESEND_RECEIPT_NOT_FOUND", "The receipt endpoint is unavailable.")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, resendWebhookLimit))
		if err != nil {
			if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
				writeNotificationProblem(w, http.StatusRequestEntityTooLarge, "RESEND_RECEIPT_TOO_LARGE", "The receipt exceeds the allowed size.")
			} else {
				writeNotificationProblem(w, http.StatusBadRequest, "RESEND_RECEIPT_INVALID", "The receipt could not be read.")
			}
			return
		}
		now := clock().UTC()
		eventID, verified := verifyResendWebhook(key, r.Header, body, now)
		if !verified {
			writeNotificationProblem(w, http.StatusUnauthorized, "RESEND_RECEIPT_UNAUTHORIZED", "The receipt signature is invalid.")
			return
		}
		receipt, relevant, err := parseResendReceipt(eventID, body, now)
		if err != nil {
			writeNotificationProblem(w, http.StatusBadRequest, "RESEND_RECEIPT_INVALID", "The receipt payload is invalid.")
			return
		}
		if relevant {
			if err := record(r.Context(), receipt); err != nil {
				if errors.Is(err, errResendReceiptConflict) {
					writeNotificationProblem(w, http.StatusConflict, "RESEND_RECEIPT_CONFLICT", "The receipt conflicts with recorded delivery evidence.")
				} else {
					writeNotificationProblem(w, http.StatusServiceUnavailable, "RESEND_RECEIPT_UNAVAILABLE", "Receipt processing is temporarily unavailable.")
				}
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	}), nil
}

func verifyResendWebhook(key []byte, headers http.Header, body []byte, now time.Time) (string, bool) {
	ids, timestamps, signatures := headers.Values("Svix-Id"), headers.Values("Svix-Timestamp"), headers.Values("Svix-Signature")
	if len(ids) != 1 || len(timestamps) != 1 || len(signatures) != 1 || !resendEventIDPattern.MatchString(ids[0]) ||
		len(timestamps[0]) > 12 || len(signatures[0]) > 512 {
		return "", false
	}
	seconds, err := strconv.ParseInt(timestamps[0], 10, 64)
	attempted := time.Unix(seconds, 0)
	if err != nil || strconv.FormatInt(seconds, 10) != timestamps[0] ||
		attempted.Before(now.Add(-resendWebhookWindow)) || attempted.After(now.Add(resendWebhookWindow)) {
		return "", false
	}
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, ids[0]+"."+timestamps[0]+".")
	_, _ = mac.Write(body)
	expected := mac.Sum(nil)
	for _, signature := range strings.Fields(signatures[0]) {
		if version, value, found := strings.Cut(signature, ","); found && version == "v1" {
			decoded, err := base64.StdEncoding.Strict().DecodeString(value)
			if err == nil && hmac.Equal(decoded, expected) {
				return ids[0], true
			}
		}
	}
	return "", false
}

func parseResendReceipt(eventID string, body []byte, now time.Time) (resendReceipt, bool, error) {
	var wire struct {
		Type      string    `json:"type"`
		CreatedAt time.Time `json:"created_at"`
		Data      struct {
			CreatedAt time.Time         `json:"created_at"`
			MessageID string            `json:"email_id"`
			From      string            `json:"from"`
			Tags      map[string]string `json:"tags"`
			Bounce    struct {
				Type string `json:"type"`
			} `json:"bounce"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &wire) != nil || wire.Type == "" {
		return resendReceipt{}, false, ErrInvalidRequest
	}
	reference := wire.Data.Tags[resendDispatchTag]
	if reference == "" {
		return resendReceipt{}, false, nil
	}
	event := resendReceipt{EventID: eventID, Reference: reference, MessageID: wire.Data.MessageID, Type: wire.Type,
		SenderDigest: resendSenderDigest(wire.Data.From), OccurredAt: wire.CreatedAt.UTC().Truncate(time.Microsecond),
		MessageCreatedAt: wire.Data.CreatedAt.UTC().Truncate(time.Microsecond)}
	switch event.Type {
	case "email.sent", "email.delivery_delayed":
		event.Status = DeliverySent
	case "email.delivered", "email.complained":
		event.Status = DeliveryDelivered
	case "email.failed", "email.suppressed":
		event.Status = DeliveryFailed
		event.Code = "RESEND_" + strings.ToUpper(strings.TrimPrefix(event.Type, "email."))
	case "email.bounced":
		switch wire.Data.Bounce.Type {
		case "Permanent":
			event.Status, event.Code = DeliveryFailed, "RESEND_BOUNCED"
		case "Transient", "Undetermined":
			event.Status = DeliverySent
		default:
			return resendReceipt{}, false, ErrInvalidRequest
		}
	default:
		return resendReceipt{}, false, nil
	}
	if !uuidPattern.MatchString(event.Reference) || !canonicalResendMessageID(event.MessageID) ||
		event.SenderDigest == "" || event.OccurredAt.IsZero() || event.MessageCreatedAt.IsZero() ||
		event.OccurredAt.After(now.Add(resendWebhookWindow)) || event.MessageCreatedAt.After(event.OccurredAt) {
		return resendReceipt{}, false, ErrInvalidRequest
	}
	return event, true, nil
}
