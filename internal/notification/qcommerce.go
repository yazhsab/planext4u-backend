package notification

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/qcommercedispatch"
)

const QCommerceRiderOfferTemplate = "qcommerce-rider-offer"
const QCommerceCustomerCodeTemplate = "qcommerce-customer-code-ready"

type QCommerceNotifier struct {
	service *Service
	version int64
}

func NewQCommerceNotifier(s *Service, version int64) (*QCommerceNotifier, error) {
	if s == nil || version < 1 || version > 1_000_000 {
		return nil, ErrInvalidRequest
	}
	return &QCommerceNotifier{s, version}, nil
}
func validQScope(t, c string) bool {
	return uuidPattern.MatchString(t) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(c)
}
func validQUUID(v string) bool {
	u, e := uuid.Parse(v)
	return e == nil && u != uuid.Nil && u.String() == v
}

// Readiness means a real configured push provider and both published templates;
// it deliberately does not promise device delivery or override user preferences.
func (n *QCommerceNotifier) Available(ctx context.Context, t, c string) error {
	if !validQScope(t, c) {
		return ErrInvalidRequest
	}
	if n.service.providers[ChannelPush] == nil {
		return ErrNotFound
	}
	for _, key := range []string{QCommerceRiderOfferTemplate, QCommerceCustomerCodeTemplate} {
		if _, e := n.template(ctx, t, c, key, "en"); e != nil {
			return e
		}
	}
	return nil
}
func (n *QCommerceNotifier) template(ctx context.Context, t, c, key, locale string) (Template, error) {
	template, e := n.service.repository.Template(ctx, t, c, key, n.version, locale, ChannelPush)
	if errors.Is(e, ErrNotFound) && locale != "en" {
		template, e = n.service.repository.Template(ctx, t, c, key, n.version, "en", ChannelPush)
	}
	if e != nil {
		return template, e
	}
	if template.Status != TemplatePublished {
		return template, ErrNotFound
	}
	expected := []string{"order_id"}
	if key == QCommerceRiderOfferTemplate {
		expected = []string{"facility_label"}
	}
	if !reflect.DeepEqual(template.Variables, expected) {
		return template, ErrInvalidRequest
	}
	return template, nil
}
func (n *QCommerceNotifier) SendOffer(ctx context.Context, v fulfillment.QCommerceOfferNotification) error {
	if !validQScope(v.TenantID, v.Country) || !validQUUID(v.RiderID) || !validQUUID(v.TaskID) || v.TaskRevision < 1 || len(v.FacilityLabel) == 0 || len(v.FacilityLabel) > 200 || strings.ContainsAny(v.FacilityLabel, "\x00\r\n") {
		return ErrInvalidRequest
	}
	expected := uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-offer:"+v.TaskID+":"+strconv.FormatInt(v.TaskRevision, 10)+":"+v.RiderID)).String()
	if v.ID != expected {
		return ErrInvalidRequest
	}
	return n.send(ctx, v.TenantID, v.Country, v.RiderID, v.ID, QCommerceRiderOfferTemplate, map[string]string{"facility_label": v.FacilityLabel}, map[string]string{"deep_link": "/app/delivery/tasks/" + v.TaskID, "task_id": v.TaskID, "task_revision": strconv.FormatInt(v.TaskRevision, 10)})
}
func (n *QCommerceNotifier) SendCodeReady(ctx context.Context, v qcommercedispatch.CustomerOTPNotification) error {
	if !validQScope(v.TenantID, v.Country) || !validQUUID(v.CustomerID) || !validQUUID(v.TaskID) || !validQUUID(v.OrderID) || v.Revision < 1 || v.ExpiresAt.IsZero() {
		return ErrInvalidRequest
	}
	expected := uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-customer-otp:"+v.TaskID+":"+strconv.FormatInt(v.Revision, 10))).String()
	if v.ID != expected {
		return ErrInvalidRequest
	}
	if !n.service.clock().UTC().Before(v.ExpiresAt) {
		return ErrInvalidRequest
	}
	return n.send(ctx, v.TenantID, v.Country, v.CustomerID, v.ID, QCommerceCustomerCodeTemplate, map[string]string{"order_id": v.OrderID}, map[string]string{"deep_link": "/app/orders/" + v.OrderID, "order_id": v.OrderID, "task_id": v.TaskID, "code_revision": strconv.FormatInt(v.Revision, 10)})
}
func (n *QCommerceNotifier) send(ctx context.Context, t, c, subject, event, key string, variables, data map[string]string) error {
	if e := n.Available(ctx, t, c); e != nil {
		return e
	}
	endpoints, e := n.service.DeviceEndpoints(ctx, t, c, subject)
	if e != nil {
		return e
	}
	for _, endpoint := range endpoints {
		template, e := n.template(ctx, t, c, key, endpoint.Locale)
		if e != nil {
			return e
		}
		seed := key + ":" + event + ":" + endpoint.ID
		digest := sha256.Sum256([]byte(seed))
		trace := sha256.Sum256([]byte("trace:" + seed))
		span := sha256.Sum256([]byte("span:" + seed))
		bodyData := cloneStringMap(data)
		bodyData["source_notice_id"] = event
		delivery, e := n.service.Queue(ctx, QueueCommand{TenantID: t, Country: c, SubjectID: subject, RecipientRef: endpoint.ID, Channel: ChannelPush, Purpose: PurposeTransactional, TemplateKey: key, TemplateVersion: n.version, Locale: template.Locale, Variables: variables, Data: bodyData, IdempotencyKey: "qcommerce-" + hex.EncodeToString(digest[:]), CorrelationID: event, CausationID: event, Traceparent: "00-" + hex.EncodeToString(trace[:16]) + "-" + hex.EncodeToString(span[:8]) + "-01"})
		if e != nil {
			return e
		}
		expectedSubject, expectedBody, e := render(template, variables)
		if e != nil {
			return e
		}
		if delivery.Country != c || delivery.SubjectID != subject || delivery.RecipientRef != endpoint.ID || delivery.TemplateKey != key || delivery.RenderedSubject != expectedSubject || delivery.RenderedBody != expectedBody || !reflect.DeepEqual(delivery.Data, bodyData) {
			return ErrConflict
		}
		if e = n.service.Process(ctx, t, delivery.ID); e != nil {
			return e
		}
	}
	return nil
}

func registerQCommerceNotifications(mux *http.ServeMux, service *Service, secret []byte, version int64) error {
	n, e := NewQCommerceNotifier(service, version)
	if e != nil {
		return e
	}
	register := func(path string, consume func(context.Context, []byte) error) {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			defer r.Body.Close()
			b, e := io.ReadAll(io.LimitReader(r.Body, 16*1024+1))
			if e != nil || len(b) == 0 || len(b) > 16*1024 {
				writeNotificationProblem(w, 422, "Q_NOTIFICATION_INVALID", "The delivery notification is invalid.")
				return
			}
			provided, e := hex.DecodeString(strings.TrimSpace(r.Header.Get("X-Planext4u-Internal-Signature")))
			mac := hmac.New(sha256.New, secret)
			mac.Write([]byte(r.Method + "\n" + path + "\n"))
			mac.Write(b)
			if e != nil || !hmac.Equal(provided, mac.Sum(nil)) {
				writeNotificationProblem(w, 401, "Q_NOTIFICATION_UNAUTHORIZED", "The internal signature is invalid.")
				return
			}
			e = consume(r.Context(), b)
			if e != nil {
				status := 503
				if errors.Is(e, ErrInvalidRequest) {
					status = 422
				}
				writeNotificationProblem(w, status, "Q_NOTIFICATION_PENDING", "The delivery notification is unavailable or pending retry.")
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}
	decode := func(b []byte, v any) bool {
		d := json.NewDecoder(strings.NewReader(string(b)))
		d.DisallowUnknownFields()
		return d.Decode(v) == nil && d.Decode(&struct{}{}) == io.EOF
	}
	register("/internal/v1/qcommerce/rider-offers", func(ctx context.Context, b []byte) error {
		var v fulfillment.QCommerceOfferNotification
		if !decode(b, &v) {
			return ErrInvalidRequest
		}
		return n.SendOffer(ctx, v)
	})
	register("/internal/v1/qcommerce/customer-code-ready", func(ctx context.Context, b []byte) error {
		var v qcommercedispatch.CustomerOTPNotification
		if !decode(b, &v) {
			return ErrInvalidRequest
		}
		return n.SendCodeReady(ctx, v)
	})
	register("/internal/v1/qcommerce/channel-readiness", func(ctx context.Context, b []byte) error {
		var v struct {
			TenantID string `json:"tenant_id"`
			Country  string `json:"country"`
		}
		if !decode(b, &v) {
			return ErrInvalidRequest
		}
		return n.Available(ctx, v.TenantID, v.Country)
	})
	return nil
}
