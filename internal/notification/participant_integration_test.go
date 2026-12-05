//go:build integration

package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/participants"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type lifecycleProvider struct {
	calls   atomic.Int32
	mu      sync.Mutex
	started chan struct{}
	release chan struct{}
}

func (p *lifecycleProvider) Send(ctx context.Context, _ ProviderMessage) (ProviderReceipt, error) {
	p.calls.Add(1)
	p.mu.Lock()
	started, release := p.started, p.release
	p.mu.Unlock()
	if started != nil {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return ProviderReceipt{}, ctx.Err()
		}
	}
	return ProviderReceipt{ProviderMessageID: "synthetic-dispatch-" + uuid.NewString(), Status: DeliverySent}, nil
}

func TestPostgresNotificationLifecycleDispatchConsentOutageAndConcurrentRejection(t *testing.T) {
	raw := os.Getenv("PARTICIPANT_NOTIFICATION_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("PARTICIPANT_NOTIFICATION_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	owner, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	err = runner.Up(ctx, all, "all")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	restricted := func(role string) *pgxpool.Pool {
		c, e := pgxpool.ParseConfig(raw)
		if e != nil {
			t.Fatal(e)
		}
		c.ConnConfig.RuntimeParams["application_name"] = role + "-notification-lifecycle-test"
		c.MaxConns = 5
		c.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error { _, e := conn.Exec(ctx, "SET ROLE "+role); return e }
		p, e := pgxpool.NewWithConfig(ctx, c)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	pool, admin := restricted("planext4u_notification_runtime"), restricted("planext4u_admin_runtime")
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenant, subject := uuid.NewString(), uuid.NewString()
	if _, err = owner.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, subject, tenant, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	cipher, _ := NewAESGCMTokenCipher(map[int][]byte{1: bytes.Repeat([]byte{1}, 32)}, 1)
	repo, _ := NewPostgresRepository(pool, cipher)
	if err = repo.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	provider := &lifecycleProvider{}
	service, _ := NewService(repo, map[Channel]Provider{ChannelEmail: provider}, func() time.Time { return now })
	guard, _ := participants.NewService(pool, func() time.Time { return now })
	if err = guard.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	service.SetParticipantGuard(guard)
	lifecycle, _ := participants.NewService(admin, func() time.Time { return now })
	mutate := func(action string, payload any) error {
		raw, _ := json.Marshal(payload)
		a := participants.Authorization{TenantID: tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent notification recipient review"}
		return lifecycle.Apply(ctx, a, action, subject, raw)
	}
	if _, err = service.PublishTemplate(ctx, Template{TenantID: tenant, Country: "IN", Key: "lifecycle-test", Version: 1, Locale: "en", Channel: ChannelEmail, Subject: "Synthetic notification", Body: "Account status was updated.", Variables: []string{}}); err != nil {
		t.Fatal(err)
	}
	command := func(purpose Purpose) QueueCommand {
		return QueueCommand{TenantID: tenant, Country: "IN", SubjectID: subject, RecipientRef: "synthetic-mailbox-ref", Channel: ChannelEmail, Purpose: purpose, TemplateKey: "lifecycle-test", TemplateVersion: 1, Locale: "en", Variables: map[string]string{}, IdempotencyKey: uuid.NewString(), CorrelationID: uuid.NewString(), CausationID: uuid.NewString(), Traceparent: "00-11111111111111111111111111111111-2222222222222222-01"}
	}
	queue := func(purpose Purpose) Delivery {
		t.Helper()
		delivery, e := service.Queue(ctx, command(purpose))
		if e != nil {
			t.Fatal(e)
		}
		return delivery
	}
	pending := queue(PurposeTransactional)
	if err = mutate(participants.Register, participants.Input{IdentityID: subject, Roles: []string{participants.Roles[0]}, PrimaryRole: participants.Roles[0]}); err != nil {
		t.Fatal(err)
	}
	if err = service.Process(ctx, tenant, pending.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := repo.Delivery(ctx, tenant, pending.ID)
	if err != nil || stored.Status != DeliverySuppressed || stored.SuppressionReason != "PARTICIPANT_NOT_ONLINE" || provider.calls.Load() != 0 {
		t.Fatal("queued-before-registration was sent", stored, err, provider.calls.Load())
	}
	if d := queue(PurposeTransactional); d.Status != DeliverySuppressed {
		t.Fatal("REGISTERED recipient queued", d)
	}
	if err = mutate(participants.SetStatus, participants.StatusInput{IdentityID: subject, ExpectedRevision: 1, Status: participants.Rejected}); err != nil {
		t.Fatal(err)
	}
	recovery := queue(PurposeSecurity)
	if err = service.Process(ctx, tenant, recovery.ID); err != nil || provider.calls.Load() != 1 {
		t.Fatal("account recovery exception blocked", err, provider.calls.Load())
	}
	if err = mutate(participants.SetStatus, participants.StatusInput{IdentityID: subject, ExpectedRevision: 2, Status: participants.Registered}); err != nil {
		t.Fatal(err)
	}
	if err = mutate(participants.SetStatus, participants.StatusInput{IdentityID: subject, ExpectedRevision: 3, Status: participants.Online, VerificationReference: "independent-document-verification"}); err != nil {
		t.Fatal(err)
	}
	contactability, err := NewPostgresContactabilityGuard(restricted("planext4u_notification_runtime"))
	if err != nil || contactability.Ready(ctx) != nil {
		t.Fatal("recipient authority unavailable", err)
	}
	// Use the same Identity consent writer and contactability authority used
	// by the production notification service.
	service.SetContactabilityGuard(contactability)
	consent := testMarketingConsentWriter(t, ctx, owner, raw, tenant, subject)
	publishTestMarketingPolicy(t, ctx, owner, tenant, "IN", "fixture-marketing")
	consent(true, "fixture-marketing")
	if _, err = service.UpdatePreference(ctx, tenant, subject, PurposeMarketing, ChannelEmail, true, 0); err != nil {
		t.Fatal(err)
	}
	marketing := queue(PurposeMarketing)
	if marketing.Status != DeliveryQueued {
		t.Fatal("positive marketing admission unavailable", marketing.SuppressionReason)
	}
	consent(false, "fixture-marketing")
	if err = service.Process(ctx, tenant, marketing.ID); err != nil {
		t.Fatal(err)
	}
	if d, e := repo.Delivery(ctx, tenant, marketing.ID); e != nil || d.Status != DeliverySuppressed || d.SuppressionReason != "CONSENT_NOT_GRANTED" || provider.calls.Load() != 1 {
		t.Fatal("stale consent dispatched", d, e, provider.calls.Load())
	}
	service, _ = NewService(repo, map[Channel]Provider{ChannelEmail: provider}, func() time.Time { return now })
	service.SetParticipantGuard(guard)
	preference := queue(PurposeTransactional)
	if _, err = service.UpdatePreference(ctx, tenant, subject, PurposeTransactional, ChannelEmail, false, 0); err != nil {
		t.Fatal(err)
	}
	if err = service.Process(ctx, tenant, preference.ID); err != nil {
		t.Fatal(err)
	}
	if d, e := repo.Delivery(ctx, tenant, preference.ID); e != nil || d.Status != DeliverySuppressed || d.SuppressionReason != "PREFERENCE_DISABLED" || provider.calls.Load() != 1 {
		t.Fatal("stale preference dispatched", d, e, provider.calls.Load())
	}
	if _, err = service.UpdatePreference(ctx, tenant, subject, PurposeTransactional, ChannelEmail, true, 1); err != nil {
		t.Fatal(err)
	}
	outage := queue(PurposeTransactional)
	unavailablePool, e := pgxpool.New(ctx, raw)
	if e != nil {
		t.Fatal(e)
	}
	unavailablePool.Close()
	unavailableGuard, _ := participants.NewService(unavailablePool, func() time.Time { return now })
	service.SetParticipantGuard(unavailableGuard)
	if _, err = service.Queue(ctx, command(PurposeTransactional)); !errors.Is(err, ErrAuthorityUnavailable) {
		t.Fatal("queue bypassed missing authority", err)
	}
	if err = service.Process(ctx, tenant, outage.ID); !errors.Is(err, ErrAuthorityUnavailable) {
		t.Fatal("dispatch bypassed missing authority", err)
	}
	if d, e := repo.Delivery(ctx, tenant, outage.ID); e != nil || d.Status != DeliveryQueued || provider.calls.Load() != 1 {
		t.Fatal("outage lost durable queue or sent", d, e, provider.calls.Load())
	}
	service.SetParticipantGuard(guard)
	var waitMilliseconds int64
	if err = owner.QueryRow(ctx, `
        SELECT greatest(ceil(extract(epoch FROM (next_attempt_at-clock_timestamp()))*1000),0)::bigint
        FROM notification.deliveries WHERE tenant_id=$1 AND id=$2
    `, tenant, outage.ID).Scan(&waitMilliseconds); err != nil {
		t.Fatal(err)
	}
	timer := time.NewTimer(time.Duration(waitMilliseconds) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err = service.Process(ctx, tenant, outage.ID); err != nil || provider.calls.Load() != 2 {
		t.Fatal("durable queue did not recover", err, provider.calls.Load())
	}
	// An actual send and effective rejection serialize on the same tenant lock.
	concurrent := queue(PurposeTransactional)
	provider.mu.Lock()
	provider.started = make(chan struct{})
	provider.release = make(chan struct{})
	started, release := provider.started, provider.release
	provider.mu.Unlock()
	processed := make(chan error, 1)
	go func() { processed <- service.Process(ctx, tenant, concurrent.ID) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	rejected := make(chan error, 1)
	go func() {
		rejected <- mutate(participants.SetStatus, participants.StatusInput{IdentityID: subject, ExpectedRevision: 4, Status: participants.Rejected})
	}()
	deadline := time.Now().Add(time.Second)
	for {
		var waiting bool
		e := owner.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND application_name='planext4u_admin_runtime-notification-lifecycle-test' AND wait_event='advisory')`).Scan(&waiting)
		if e != nil {
			t.Fatal(e)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("rejection did not serialize with in-flight dispatch")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case e := <-rejected:
		t.Fatal("rejection became effective before bounded send completed", e)
	default:
	}
	close(release)
	if err = <-processed; err != nil {
		t.Fatal(err)
	}
	if err = <-rejected; err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	provider.started = nil
	provider.release = nil
	provider.mu.Unlock()
	if d := queue(PurposeTransactional); d.Status != DeliverySuppressed || provider.calls.Load() != 3 {
		t.Fatal("effective rejection allowed a later send", d, provider.calls.Load())
	}
}
