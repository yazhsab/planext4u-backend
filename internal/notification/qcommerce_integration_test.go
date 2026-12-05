//go:build integration

package notification

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/participants"
	"github.com/yazhsab/planext4u-backend/internal/qcommercedispatch"
)

type qPushCapture struct {
	calls    atomic.Int32
	fail     atomic.Bool
	mu       sync.Mutex
	messages []ProviderMessage
}

func (p *qPushCapture) Send(_ context.Context, v ProviderMessage) (ProviderReceipt, error) {
	p.calls.Add(1)
	p.mu.Lock()
	p.messages = append(p.messages, v)
	p.mu.Unlock()
	if p.fail.Load() {
		return ProviderReceipt{}, &ProviderError{Code: "SYNTHETIC_RETRY", Retryable: true}
	}
	return ProviderReceipt{ProviderMessageID: "synthetic-q-push-" + v.DeliveryID, Status: DeliverySent}, nil
}

func TestPostgresQcommerceNotificationTransportReadinessPrivacyReplayAndLifecycle(t *testing.T) {
	raw := os.Getenv("QCOMMERCE_NOTIFICATION_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("QCOMMERCE_NOTIFICATION_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	owner, e := pgxpool.New(ctx, raw)
	if e != nil {
		t.Fatal(e)
	}
	defer owner.Close()
	all, e := migrations.Discover("../../migrations")
	if e != nil {
		t.Fatal(e)
	}
	conn, e := owner.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	e = runner.Up(ctx, all, "all")
	conn.Release()
	if e != nil {
		t.Fatal(e)
	}
	restricted := func(role string) *pgxpool.Pool {
		t.Helper()
		cfg, e := pgxpool.ParseConfig(raw)
		if e != nil {
			t.Fatal(e)
		}
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, e := c.Exec(ctx, "SET ROLE "+role); return e }
		p, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	pool, admin := restricted("planext4u_notification_runtime"), restricted("planext4u_admin_runtime")
	var tick atomic.Int64
	tick.Store(time.Now().UTC().Truncate(time.Microsecond).UnixMicro())
	clock := func() time.Time { return time.UnixMicro(tick.Load()).UTC() }
	tenant, customer, rider, task, orderID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, subject := range []string{customer, rider} {
		if _, e := owner.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, subject, tenant, clock().Add(-time.Hour)); e != nil {
			t.Fatal(e)
		}
	}
	cipher, _ := NewAESGCMTokenCipher(map[int][]byte{1: bytes.Repeat([]byte{7}, 32)}, 1)
	repo, _ := NewPostgresRepository(pool, cipher)
	if e = repo.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	push := &qPushCapture{}
	configure := func(providers map[Channel]Provider) (*Service, http.Handler) {
		t.Helper()
		s, e := NewService(repo, providers, clock)
		if e != nil {
			t.Fatal(e)
		}
		guard, _ := participants.NewService(pool, clock)
		s.SetParticipantGuard(guard)
		h, e := NewHandlerWithInternalOrderNotifications(s, bytes.Repeat([]byte{9}, 32), 1)
		if e != nil {
			t.Fatal(e)
		}
		return s, h
	}
	service, handler := configure(map[Channel]Provider{})
	server := httptest.NewServer(handler)
	defer server.Close()
	base, _ := url.Parse(server.URL)
	client, e := qcommercedispatch.NewHTTPNotificationClient(base, bytes.Repeat([]byte{9}, 32), server.Client())
	if e != nil {
		t.Fatal(e)
	}
	if e = client.QCommerceChannelAvailable(ctx, tenant, "IN"); e == nil {
		t.Fatal("missing actual push provider reported available")
	}
	// Production config is immutable after startup; replace the entire handler
	// before restarting the listener rather than mutating its provider map.
	server.Close()
	service, handler = configure(map[Channel]Provider{ChannelPush: push})
	server = httptest.NewServer(handler)
	defer server.Close()
	base, _ = url.Parse(server.URL)
	client, _ = qcommercedispatch.NewHTTPNotificationClient(base, bytes.Repeat([]byte{9}, 32), server.Client())
	if e = client.QCommerceChannelAvailable(ctx, tenant, "IN"); e == nil {
		t.Fatal("missing published templates reported available")
	}
	publish := func(key, body string, variables []string) {
		t.Helper()
		if _, e := service.PublishTemplate(ctx, Template{TenantID: tenant, Country: "IN", Key: key, Version: 1, Locale: "en", Channel: ChannelPush, Subject: "Delivery update", Body: body, Variables: variables}); e != nil {
			t.Fatal(e)
		}
	}
	publish(QCommerceCustomerCodeTemplate, "Your delivery code is ready. Open order {{order_id}}.", []string{"order_id"})
	if e = client.QCommerceChannelAvailable(ctx, tenant, "IN"); e == nil {
		t.Fatal("missing rider offer template reported available")
	}
	publish(QCommerceRiderOfferTemplate, "A delivery is available from {{facility_label}}.", []string{"facility_label"})
	if e = client.QCommerceChannelAvailable(ctx, tenant, "IN"); e != nil {
		t.Fatal("configured published channel unavailable", e)
	}
	for _, scope := range []struct{ t, c string }{{uuid.NewString(), "IN"}, {tenant, "NG"}} {
		if e = client.QCommerceChannelAvailable(ctx, scope.t, scope.c); e == nil {
			t.Fatal("other tenant/country template leakage")
		}
	}
	for _, subject := range []string{customer, rider} {
		if _, e := service.RegisterDevice(ctx, tenant, "IN", subject, "synthetic-q-device-"+subject, DeviceAndroid, "ta", "synthetic_push_token_000000000000000000000"); e != nil {
			t.Fatal(e)
		}
	}
	notice := qcommercedispatch.CustomerOTPNotification{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-customer-otp:"+task+":1")).String(), TenantID: tenant, Country: "IN", CustomerID: customer, TaskID: task, OrderID: orderID, Revision: 1, ExpiresAt: clock().Add(time.Hour)}
	if e = client.SendCustomerDeliveryOTP(ctx, notice); e != nil {
		t.Fatal(e)
	}
	if e = client.SendCustomerDeliveryOTP(ctx, notice); e != nil || push.calls.Load() != 1 {
		t.Fatal("lost ACK replay resent a sent notification", e, push.calls.Load())
	}
	offer := fulfillment.QCommerceOfferNotification{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-offer:"+task+":2:"+rider)).String(), TenantID: tenant, Country: "IN", RiderID: rider, TaskID: task, TaskRevision: 2, FacilityLabel: "Approved micro hub"}
	if e = client.SendQCommerceOffer(ctx, offer); e != nil || push.calls.Load() != 2 {
		t.Fatal("distinct offer notification collided with order/code channel", e)
	}
	// A signed payload cannot smuggle a code, target a different endpoint, or
	// broaden the published template variables. Unsigned handoff is refused.
	path := "/internal/v1/qcommerce/customer-code-ready"
	signed := func(path, signaturePath string, b []byte, secret []byte) int {
		t.Helper()
		r, e := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, bytes.NewReader(b))
		if e != nil {
			t.Fatal(e)
		}
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte("POST\n" + signaturePath + "\n"))
		mac.Write(b)
		r.Header.Set("X-Planext4u-Internal-Signature", hex.EncodeToString(mac.Sum(nil)))
		res, e := server.Client().Do(r)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		return res.StatusCode
	}
	b, _ := json.Marshal(notice)
	var fields map[string]any
	json.Unmarshal(b, &fields)
	fields["code"] = "123456"
	injected, _ := json.Marshal(fields)
	if status := signed(path, path, injected, bytes.Repeat([]byte{9}, 32)); status != 422 {
		t.Fatal("plaintext code accepted", status)
	}
	if status := signed(path, "/internal/v1/qcommerce/rider-offers", b, bytes.Repeat([]byte{9}, 32)); status != 401 {
		t.Fatal("cross-endpoint signature accepted", status)
	}
	if status := signed(path, path, b, bytes.Repeat([]byte{8}, 32)); status != 401 {
		t.Fatal("wrong HMAC accepted", status)
	}
	changed := notice
	changed.OrderID = uuid.NewString()
	if e = client.SendCustomerDeliveryOTP(ctx, changed); e == nil || push.calls.Load() != 2 {
		t.Fatal("stable notice mutated existing delivery", e)
	}
	push.mu.Lock()
	encoded, _ := json.Marshal(push.messages)
	push.mu.Unlock()
	if strings.Contains(string(encoded), "123456") || strings.Contains(string(encoded), "code_ciphertext") || !strings.Contains(string(encoded), "/app/orders/"+orderID) || !strings.Contains(string(encoded), "/app/delivery/tasks/"+task) {
		t.Fatal("private code leaked or deep link missing", string(encoded))
	}
	// A recipient opt-out is persisted suppression, never bypassed because this
	// transport handles code-ready messages. The app still exposes own code.
	p, e := service.Preference(ctx, tenant, customer, PurposeTransactional, ChannelPush)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = service.UpdatePreference(ctx, tenant, customer, PurposeTransactional, ChannelPush, false, p.Version); e != nil {
		t.Fatal(e)
	}
	notice.Revision = 2
	notice.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-customer-otp:"+task+":2")).String()
	if e = client.SendCustomerDeliveryOTP(ctx, notice); e != nil || push.calls.Load() != 2 {
		t.Fatal("transactional opt-out bypassed", e)
	}
	lifecycle, _ := participants.NewService(admin, clock)
	payload, _ := json.Marshal(participants.Input{IdentityID: rider, Roles: []string{participants.Roles[0]}, PrimaryRole: participants.Roles[0]})
	if e = lifecycle.Apply(ctx, participants.Authorization{TenantID: tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent recipient registration review"}, participants.Register, rider, payload); e != nil {
		t.Fatal(e)
	}
	offer.TaskRevision = 3
	offer.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-offer:"+task+":3:"+rider)).String()
	if e = client.SendQCommerceOffer(ctx, offer); e != nil || push.calls.Load() != 2 {
		t.Fatal("registered non-online rider got push", e)
	}
	var sent, suppressed, outbox int
	if e = owner.QueryRow(ctx, `SELECT count(*) FILTER(WHERE status='SENT'),count(*) FILTER(WHERE status='SUPPRESSED') FROM notification.deliveries WHERE tenant_id=$1`, tenant).Scan(&sent, &suppressed); e != nil || sent != 2 || suppressed != 2 {
		t.Fatal("delivery authority", sent, suppressed, e)
	}
	owner.QueryRow(ctx, `SELECT count(*) FROM messaging.outbox WHERE tenant_id=$1 AND aggregate_type='notification-delivery'`, tenant).Scan(&outbox)
	if outbox != 2 {
		t.Fatal("suppressed message produced delivery outbox", outbox)
	}
	// Process restart loads durable dedup receipts and retains provider IDs.
	server.Close()
	_, handler = configure(map[Channel]Provider{ChannelPush: push})
	server = httptest.NewServer(handler)
	defer server.Close()
	base, _ = url.Parse(server.URL)
	client, _ = qcommercedispatch.NewHTTPNotificationClient(base, bytes.Repeat([]byte{9}, 32), server.Client())
	notice.Revision = 1
	notice.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-customer-otp:"+task+":1")).String()
	if e = client.SendCustomerDeliveryOTP(ctx, notice); e != nil || push.calls.Load() != 2 {
		t.Fatal("restart repeated sent push", e)
	}
}
