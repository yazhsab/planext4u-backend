//go:build integration

package notification

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"firebase.google.com/go/v4/auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

type loseEmailAcknowledgment struct{ Repository }

func (r loseEmailAcknowledgment) UpdateDelivery(ctx context.Context, delivery Delivery) error {
	if delivery.Channel == ChannelEmail && delivery.Status == DeliverySent {
		return errors.New("synthetic loss before persisting provider acknowledgment")
	}
	return r.Repository.UpdateDelivery(ctx, delivery)
}

func TestPostgresVerifiedOrderEmailDispatchAndRecovery(t *testing.T) {
	dsn := os.Getenv("NOTIFICATION_EMAIL_DISPATCH_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("requires the owned disposable notification authority fixture")
	}
	target, err := url.Parse(dsn)
	if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
		!strings.HasPrefix(target.Path, "/p4u_authority_") {
		t.Fatal("notification email test requires an owned disposable authority database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	poolConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.MaxConns = 1
	poolConfig.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET ROLE planext4u_notification_runtime")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	cipher, err := NewAESGCMTokenCipher(map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}, 1)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := NewPostgresRepository(pool, cipher)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := admin.Exec(ctx, query, args...); err != nil {
			t.Fatal("fixture write failed", err)
		}
	}
	tenant, customer := uuid.NewString(), uuid.NewString()
	otherTenant, localSubject, disabled := uuid.NewString(), uuid.NewString(), uuid.NewString()
	const uid, mailbox = "verified-firebase-fixture", "verified@example.invalid"
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
		VALUES ($1,$2,'firebase',$3,now()),($4,$2,'local',$4,now()),($5,$2,'firebase','disabled-fixture',now())`,
		customer, tenant, uid, localSubject, disabled)
	exec(`UPDATE identity.identities SET disabled_at=now() WHERE id=$1`, disabled)
	var rawGrant bool
	if err := pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'identity.identities','SELECT')
		OR has_column_privilege(current_user,'identity.identities','provider_subject','SELECT')
		OR has_function_privilege('planext4u_admin_runtime','identity.notification_firebase_recipient(text,text,text)','EXECUTE')`).Scan(&rawGrant); err != nil || rawGrant {
		t.Fatal("verified recipient introduced a raw or unrelated grant", err)
	}
	lookup := func(scope, country, subject string, expected *string) {
		t.Helper()
		var got *string
		if err := pool.QueryRow(ctx, `SELECT identity.notification_firebase_recipient($1,$2,$3)`, scope, country, subject).Scan(&got); err != nil ||
			(expected == nil && got != nil) || (expected != nil && (got == nil || *got != *expected)) {
			t.Fatal("wrong verified recipient scope or lifecycle", err)
		}
	}
	expected := uid
	lookup(tenant, "IN", customer, &expected)
	lookup(otherTenant, "IN", customer, nil)
	lookup(tenant, "NG", customer, nil)
	lookup(tenant, "IN", localSubject, nil)
	lookup(tenant, "IN", disabled, nil)

	var status = http.StatusOK
	var calls, firebaseCalls int
	var inLookup func()
	var keys, references []string
	var duringSend func(string, string, time.Time)
	webhookKey := bytes.Repeat([]byte{83}, 24)
	webhook, err := NewResendWebhookHandler(repo, "whsec_"+base64.StdEncoding.EncodeToString(webhookKey), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	receipt := func(t *testing.T, eventID, reference, messageID, kind, sender, bounce string, created, observed time.Time, expected int) {
		t.Helper()
		body := resendFixtureBody(t, reference, messageID, kind, sender, bounce, created, observed)
		req := signedResendFixture(ctx, body, eventID, time.Now(), webhookKey)
		res := httptest.NewRecorder()
		webhook.ServeHTTP(res, req)
		assertResendFixtureResponse(t, res, expected)
	}
	provider := newTestResend(t, func(req *http.Request) (*http.Response, error) {
		calls++
		key := req.Header.Get("Idempotency-Key")
		keys = append(keys, key)
		delivery := strings.TrimPrefix(key, "p4u-notification/")
		var sealed bool
		var reference string
		var dispatched time.Time
		if err := admin.QueryRow(ctx, `SELECT status='SENDING' AND claim_token IS NOT NULL AND resend_sender_sha256=$3,
			resend_reference::text,email_dispatched_at FROM notification.deliveries WHERE tenant_id=$1 AND id=$2`,
			tenant, delivery, resendSenderDigest("orders@example.invalid")).Scan(&sealed, &reference, &dispatched); err != nil || !sealed {
			t.Fatal("provider dispatch occurred before the durable scoped checkpoint", err)
		}
		var payload struct {
			To   []string
			Tags []struct{ Name, Value string }
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || len(payload.To) != 1 || payload.To[0] != mailbox ||
			len(payload.Tags) != 1 || payload.Tags[0].Name != resendDispatchTag || payload.Tags[0].Value != reference || reference == delivery {
			t.Fatal("verified mailbox or opaque receipt correlation did not reach the isolated transport")
		}
		references = append(references, reference)
		providerID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(delivery)).String()
		if duringSend != nil {
			duringSend(reference, providerID, dispatched)
		}
		return &http.Response{StatusCode: status, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{"id":"` + providerID + `"}`))}, nil
	})
	provider.users = getFirebaseUser(func(_ context.Context, subject string) (*auth.UserRecord, error) {
		firebaseCalls++
		if subject != uid {
			t.Fatal("Firebase lookup escaped the owner UID")
		}
		if inLookup != nil {
			inLookup()
		}
		return &auth.UserRecord{UserInfo: &auth.UserInfo{UID: uid, Email: mailbox}, EmailVerified: true}, nil
	})
	makeService := func(backing Repository) *Service {
		t.Helper()
		service, err := NewService(backing, map[Channel]Provider{ChannelEmail: provider}, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		ready, close, err := ConfigurePostgresContactability(ctx, poolConfig, service, true)
		if err != nil || ready(ctx) != nil {
			t.Fatal("current contactability unavailable", err)
		}
		t.Cleanup(close)
		return service
	}
	service := makeService(repo)
	if _, err := service.PublishTemplate(ctx, Template{TenantID: tenant, Country: "IN", Key: "order-confirmation",
		Version: 1, Locale: "en", Channel: ChannelEmail, Subject: "Your order has been placed",
		Body: "Order {{order_id}}. Open Planext4U for the latest delivery details.", Variables: []string{"order_id"}}); err != nil {
		t.Fatal(err)
	}
	secret := bytes.Repeat([]byte{51}, 32)
	handler, err := NewHandlerWithInternalOrderNotifications(service, secret, 1)
	if err != nil {
		t.Fatal(err)
	}
	sendOrder := func(subject, orderID string) {
		t.Helper()
		value, err := json.Marshal(order.Notification{ID: uuid.NewString(), TenantID: tenant, Country: "IN",
			CustomerID: subject, OrderID: orderID, Status: order.StatusPlaced, Revision: 1, CreatedAt: time.Now().UTC()})
		if err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write(value)
		request := httptest.NewRequest(http.MethodPost, "/internal/v1/order-notifications", bytes.NewReader(value)).WithContext(ctx)
		request.Header.Set("X-Planext4u-Internal-Signature", hex.EncodeToString(mac.Sum(nil)))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Fatalf("signed order event status=%d", response.Code)
		}
	}
	queuedID := func(name, subject string) string {
		t.Helper()
		sendOrder(subject, name)
		var id string
		if err := admin.QueryRow(ctx, `SELECT id::text FROM notification.deliveries
			WHERE tenant_id=$1 AND subject_id=$2 AND channel='EMAIL' AND rendered_body LIKE '%' || $3 || '%'`,
			tenant, subject, name).Scan(&id); err != nil {
			t.Fatal("signed order did not queue a confirmation", err)
		}
		return id
	}
	stored := func(id string, want DeliveryStatus, code string) Delivery {
		t.Helper()
		value, err := repo.Delivery(ctx, tenant, id)
		if err != nil || value.Status != want || value.LastErrorCode != code {
			t.Fatalf("state=%s error-code=%s expected=%s/%s err=%v", value.Status, value.LastErrorCode, want, code, err)
		}
		return value
	}
	due := func(id string) {
		exec(`UPDATE notification.deliveries SET next_attempt_at=clock_timestamp()-interval '1 second' WHERE id=$1`, id)
	}
	expire := func(id string) {
		exec(`UPDATE notification.deliveries SET claim_until=clock_timestamp()-interval '1 second' WHERE id=$1`, id)
		if _, err := repo.QueuedDeliveryIDs(ctx, 100); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("recovers crash before dispatch and rejects stale workers", func(t *testing.T) {
		id := queuedID("order-before-dispatch", customer)
		old, claimed, err := repo.ClaimDelivery(ctx, tenant, id, time.Now())
		if err != nil || !claimed {
			t.Fatal("expected an initial claim", err)
		}
		expire(id)
		stored(id, DeliveryQueued, "DELIVERY_LEASE_EXPIRED")
		due(id)
		next, claimed, err := repo.ClaimDelivery(ctx, tenant, id, time.Now())
		if err != nil || !claimed || old.claimToken == next.claimToken {
			t.Fatal("missing independent claim token", err)
		}
		old.Status = DeliverySent
		if !errors.Is(repo.UpdateDelivery(ctx, old), ErrConflict) || !errors.Is(repo.MarkEmailDispatch(ctx, old), ErrConflict) {
			t.Fatal("expired worker crossed the current claim")
		}
		expire(id)
		due(id)
		before := calls
		if err := service.Process(ctx, tenant, id); err != nil || calls != before+1 {
			t.Fatal("pre-dispatch crash did not recover", err)
		}
		stored(id, DeliverySent, "")
	})
	t.Run("does not resend after accepted provider response and lost owner acknowledgment", func(t *testing.T) {
		id := queuedID("order-lost-acknowledgment", customer)
		before := calls
		interrupted := makeService(loseEmailAcknowledgment{repo})
		if err := interrupted.Process(ctx, tenant, id); err == nil || calls != before+1 {
			t.Fatal("provider acknowledgment loss did not reach the expected boundary", err)
		}
		var receiptMigration []migrations.Migration
		for _, migration := range all {
			if migration.Service == "notification" && migration.Version == 9 {
				receiptMigration = append(receiptMigration, migration)
			}
		}
		if len(receiptMigration) != 1 {
			t.Fatal("expected the original Resend receipt migration")
		}
		if err := runner.Down(ctx, receiptMigration, "notification", 1); err == nil ||
			!strings.Contains(err.Error(), "downgrade would discard Resend receipt authority") {
			t.Fatal("rollback did not preserve the active dispatch fence", err)
		}
		expire(id)
		stored(id, DeliveryFailed, "PROVIDER_RESULT_UNKNOWN")
		sendOrder(customer, "order-lost-acknowledgment")
		if err := service.Process(ctx, tenant, id); !errors.Is(err, ErrConflict) || calls != before+1 {
			t.Fatal("an ambiguous delivery reached the provider again", err)
		}
		reference := references[before]
		providerID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(id)).String()
		observed := time.Now().UTC()
		created := observed.Add(-time.Second)
		post := func(eventID, kind, bounce string, expected int) {
			t.Helper()
			receipt(t, eventID, reference, providerID, kind, "orders@example.invalid", bounce, created, observed, expected)
		}
		receipt(t, "msg_foreign_sender", reference, providerID, "email.delivered", "wrong@example.invalid", "", created, observed, 200)
		stored(id, DeliveryFailed, "PROVIDER_RESULT_UNKNOWN")
		post("msg_transient", "email.bounced", "Transient", 200)
		stored(id, DeliverySent, "")
		if applied, err := service.RecordReceipt(ctx, tenant, id, ProviderReceipt{
			ReceiptID: "other-channel-fixture", ProviderMessageID: providerID,
			Status: DeliveryFailed, ErrorCode: "UNRELATED_RECEIPT", OccurredAt: observed,
		}); applied || !errors.Is(err, ErrConflict) {
			t.Fatal("a generic receipt could change signed Resend delivery evidence", err)
		}
		post("msg_delivered", "email.delivered", "", 200)
		post("msg_delivered", "email.delivered", "", 200)
		post("msg_delivered", "email.failed", "", 409)
		post("msg_stale_sent", "email.sent", "", 200)
		post("msg_final_conflict", "email.failed", "", 200)
		final := stored(id, DeliveryDelivered, "")
		if final.ProviderMessageID != providerID || calls != before+1 {
			t.Fatal("verified delivery did not repair the lost acknowledgment without another send")
		}
		var count, conflicting int
		if err := admin.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE disposition='CONFLICT')
			FROM notification.resend_receipts WHERE delivery_id=$1`, id).Scan(&count, &conflicting); err != nil || count != 4 || conflicting != 1 {
			t.Fatalf("receipt dedupe or conflicting evidence lost: count=%d conflicts=%d err=%v", count, conflicting, err)
		}
		other := queuedID("order-unrelated-receipt", customer)
		claim, claimed, err := repo.ClaimDelivery(ctx, tenant, other, time.Now())
		if err != nil || !claimed {
			t.Fatal("could not prepare distinct receipt scope", err)
		}
		otherReference, err := repo.MarkResendDispatch(ctx, claim, "orders@example.invalid")
		if err != nil {
			t.Fatal(err)
		}
		receipt(t, "msg_duplicate_message", otherReference, providerID, "email.delivered", "orders@example.invalid", "", created, observed, 409)
		stored(other, DeliverySending, "")
	})
	t.Run("definite rate limit retries by the same idempotency key", func(t *testing.T) {
		id := queuedID("order-rate-limit", customer)
		before := calls
		status = http.StatusTooManyRequests
		defer func() { status = http.StatusOK }()
		if err := service.Process(ctx, tenant, id); !errors.Is(err, ErrProviderRetryable) || calls != before+1 {
			t.Fatal("bounded provider rejection did not requeue", err)
		}
		stored(id, DeliveryQueued, "RATE_LIMITED")
		if err := service.Process(ctx, tenant, id); !errors.Is(err, ErrConflict) || calls != before+1 {
			t.Fatal("direct processing bypassed the backoff deadline", err)
		}
		due(id)
		status = http.StatusOK
		if err := service.Process(ctx, tenant, id); err != nil || calls != before+2 || keys[before] != keys[before+1] || references[before] != references[before+1] {
			t.Fatal("safe provider retry lost its exact key", err)
		}
		stored(id, DeliverySent, "")
	})
	t.Run("receipt can win before transport acknowledgment", func(t *testing.T) {
		id := queuedID("order-webhook-first", customer)
		duringSend = func(reference, providerID string, marked time.Time) {
			// Both wire timestamps come from the same provider clock.
			receipt(t, "msg_webhook_first", reference, providerID, "email.delivered", "orders@example.invalid", "", marked, marked, 200)
		}
		defer func() { duringSend = nil }()
		before := calls
		if err := service.Process(ctx, tenant, id); err != nil || calls != before+1 {
			t.Fatal("late HTTP acknowledgment conflicted with the signed receipt", err)
		}
		stored(id, DeliveryDelivered, "")
	})
	t.Run("checks consent after Firebase and never resolves a non-Firebase identity", func(t *testing.T) {
		before, beforeFirebase := calls, firebaseCalls
		local := queuedID("order-without-firebase", localSubject)
		if err := service.Process(ctx, tenant, local); err != nil {
			t.Fatal(err)
		}
		value := stored(local, DeliverySuppressed, "")
		if value.SuppressionReason != "VERIFIED_EMAIL_UNAVAILABLE" || before != calls || beforeFirebase != firebaseCalls {
			t.Fatal("a non-Firebase buyer reached provider discovery")
		}
		id := queuedID("order-opt-out-during-resolution", customer)
		inLookup = func() {
			exec(`INSERT INTO notification.preferences(tenant_id,subject_id,purpose,channel,enabled,version,updated_at)
				VALUES($1,$2,'TRANSACTIONAL','EMAIL',false,1,now())`, tenant, customer)
		}
		defer func() { inLookup = nil }()
		if err := service.Process(ctx, tenant, id); err != nil {
			t.Fatal(err)
		}
		value = stored(id, DeliverySuppressed, "")
		if value.SuppressionReason != "PREFERENCE_DISABLED" || before != calls || firebaseCalls != beforeFirebase+1 {
			t.Fatal("changed preference was ignored during Firebase resolution")
		}
	})
	var storedAddress, duplicateOrders bool
	if err := admin.QueryRow(ctx, `SELECT
		EXISTS(SELECT FROM notification.deliveries d WHERE to_jsonb(d)::text LIKE '%'||$2||'%')
		OR EXISTS(SELECT FROM messaging.outbox o WHERE to_jsonb(o)::text LIKE '%'||$2||'%')
		OR EXISTS(SELECT FROM notification.resend_receipts r WHERE to_jsonb(r)::text LIKE '%'||$2||'%'),
		EXISTS(SELECT FROM notification.deliveries WHERE tenant_id=$1 GROUP BY rendered_body HAVING count(*)>1)`,
		tenant, mailbox).Scan(&storedAddress, &duplicateOrders); err != nil || storedAddress || duplicateOrders {
		t.Fatal("a private mailbox was stored or signed order replay duplicated the delivery", err)
	}
}
