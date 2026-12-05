//go:build integration

package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type contactProvider struct {
	calls            atomic.Int32
	started, release chan struct{}
}

func (p *contactProvider) Send(ctx context.Context, _ ProviderMessage) (ProviderReceipt, error) {
	p.calls.Add(1)
	if p.started != nil {
		close(p.started)
		select {
		case <-p.release:
		case <-ctx.Done():
			return ProviderReceipt{}, ctx.Err()
		}
	}
	return ProviderReceipt{Status: DeliverySent, ProviderMessageID: "synthetic-provider-ack"}, nil
}

type contactTokens struct{ started, release chan struct{} }

func (p *contactTokens) AccessToken(ctx context.Context, _ string) (string, error) {
	close(p.started)
	select {
	case <-p.release:
		return strings.Repeat("synthetic", 5), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

type contactTransport struct {
	calls atomic.Int32
	token atomic.Value
}

func (p *contactTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	p.calls.Add(1)
	var payload struct{ Message struct{ Token string } }
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		return nil, err
	}
	p.token.Store(payload.Message.Token)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"name":"synthetic-fcm-ack"}`)), Header: make(http.Header)}, nil
}

func TestPostgresNotificationContactabilityDeniesEffectiveDeletionWithoutChangingMoneyAuthority(t *testing.T) {
	raw := os.Getenv("NOTIFICATION_CONTACTABILITY_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("NOTIFICATION_CONTACTABILITY_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	owner, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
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
	pool := func(name string) *pgxpool.Pool {
		c, e := pgxpool.ParseConfig(raw)
		if e != nil {
			t.Fatal(e)
		}
		c.MaxConns = 1
		c.MinConns = 0
		c.ConnConfig.RuntimeParams["application_name"] = name
		c.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, e := c.Exec(ctx, "SET ROLE planext4u_notification_runtime")
			return e
		}
		p, e := pgxpool.NewWithConfig(ctx, c)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	repositoryPool, authorityPool := pool("notification216-repository"), pool("notification216-authority")
	cipher, _ := NewAESGCMTokenCipher(map[int][]byte{1: bytes.Repeat([]byte{3}, 32)}, 1)
	repo, _ := NewPostgresRepository(repositoryPool, cipher)
	guard, _ := NewPostgresContactabilityGuard(authorityPool)
	if err = guard.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := owner.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	dbnow := func() time.Time {
		t.Helper()
		var v time.Time
		if e := owner.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&v); e != nil {
			t.Fatal(e)
		}
		return v
	}
	waitUntil := func(deadline time.Time) {
		t.Helper()
		for {
			if !dbnow().Before(deadline) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	await := func(ch <-chan error) {
		t.Helper()
		select {
		case e := <-ch:
			if e != nil {
				t.Fatal(e)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	waitBlocked := func(application string) {
		t.Helper()
		for {
			var blocked bool
			if e := owner.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE application_name=$1 AND wait_event_type='Lock')`, application).Scan(&blocked); e != nil {
				t.Fatal(e)
			}
			if blocked {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	fresh := func() (string, string, *Service, *contactProvider) {
		tenant, subject := uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'local',$1,clock_timestamp())`, subject, tenant)
		provider := &contactProvider{}
		// A deliberately stale application clock cannot extend the DB authority.
		stale := dbnow().Add(-24 * time.Hour)
		service, _ := NewService(repo, map[Channel]Provider{ChannelEmail: provider}, func() time.Time { return stale })
		service.SetContactabilityGuard(guard)
		for _, country := range []string{"IN", "NG"} {
			_, e := service.PublishTemplate(ctx, Template{TenantID: tenant, Country: country, Key: "contact-test", Version: 1, Locale: "en", Channel: ChannelEmail, Subject: "Synthetic", Body: "Synthetic test", Variables: []string{}})
			if e != nil {
				t.Fatal(e)
			}
		}
		return tenant, subject, service, provider
	}
	command := func(tenant, subject string, purpose Purpose) QueueCommand {
		return QueueCommand{TenantID: tenant, Country: "IN", SubjectID: subject, RecipientRef: "synthetic-recipient", Channel: ChannelEmail, Purpose: purpose, TemplateKey: "contact-test", TemplateVersion: 1, Locale: "en", Variables: map[string]string{}, IdempotencyKey: uuid.NewString(), CorrelationID: uuid.NewString(), CausationID: uuid.NewString(), Traceparent: "00-11111111111111111111111111111111-2222222222222222-01"}
	}
	deletion := func(subject, status string, deadline time.Time) {
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,$3,$4,$5)`, uuid.NewString(), subject, status, deadline.Add(-time.Hour), deadline)
	}
	suppressed := func(tenant, id string, reason string) {
		t.Helper()
		v, e := repo.Delivery(ctx, tenant, id)
		if e != nil || v.Status != DeliverySuppressed || v.SuppressionReason != reason {
			t.Fatalf("expected durable %s suppression, got status=%s reason=%s error=%v", reason, v.Status, v.SuppressionReason, e)
		}
	}
	t.Run("security_preserves_status_and_preference_exemptions_without_sessions_or_roles", func(t *testing.T) {
		tenant, subject, s, p := fresh()
		exec(`INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,revision,enrolled_at,status_changed_at,updated_at)VALUES($1,'IN',$2,ARRAY['PROGRAM_SUPPORT'],'PROGRAM_SUPPORT','REJECTED',1,clock_timestamp(),clock_timestamp(),clock_timestamp())`, tenant, subject)
		exec(`INSERT INTO notification.preferences(tenant_id,subject_id,purpose,channel,enabled,version,updated_at)VALUES($1,$2,'SECURITY','EMAIL',false,1,clock_timestamp())`, tenant, subject)
		security, e := s.Queue(ctx, command(tenant, subject, PurposeSecurity))
		if e != nil {
			t.Fatal(e)
		}
		if e = s.Process(ctx, tenant, security.ID); e != nil || p.calls.Load() != 1 {
			t.Fatal("security status/preference exemption changed", e)
		}
		normal, e := s.Queue(ctx, command(tenant, subject, PurposeTransactional))
		if e != nil {
			t.Fatal(e)
		}
		suppressed(tenant, normal.ID, participantNotOnline)
	})
	for _, status := range []string{"SCHEDULED", "COMPLETED", "CANCELLED", "FUTURE", "DISABLED"} {
		t.Run("current_"+status, func(t *testing.T) {
			tenant, subject, s, p := fresh()
			deadline := dbnow().Add(-time.Second)
			switch status {
			case "DISABLED":
				exec(`UPDATE identity.identities SET disabled_at=clock_timestamp()WHERE id=$1`, subject)
			case "FUTURE":
				deletion(subject, "SCHEDULED", dbnow().Add(time.Hour))
			default:
				if status == "COMPLETED" {
					deadline = dbnow().Add(time.Hour)
				}
				deletion(subject, status, deadline)
			}
			d, e := s.Queue(ctx, command(tenant, subject, PurposeSecurity))
			if e != nil {
				t.Fatal(e)
			}
			if e = s.Process(ctx, tenant, d.ID); e != nil {
				t.Fatal(e)
			}
			allowed := status == "CANCELLED" || status == "FUTURE"
			if allowed {
				if p.calls.Load() != 1 {
					t.Fatal("future/cancelled deletion blocked")
				}
			} else {
				suppressed(tenant, d.ID, recipientNotContactable)
				if p.calls.Load() != 0 {
					t.Fatal("ineligible security recipient dispatched")
				}
			}
			if status == "SCHEDULED" || status == "COMPLETED" {
				var historical bool
				if e = authorityPool.QueryRow(ctx, `SELECT identity.participant_is_operational($1,'IN',$2)`, tenant, subject).Scan(&historical); e != nil || !historical {
					t.Fatal("historical operational/money authority changed", e)
				}
			}
		})
	}
	t.Run("foreign_missing_case_alias_and_selected_country", func(t *testing.T) {
		tenant, subject, s, p := fresh()
		for _, foreign := range []string{uuid.NewString(), strings.ToUpper(subject)} {
			d, e := s.Queue(ctx, command(tenant, foreign, PurposeSecurity))
			if e != nil {
				t.Fatal(e)
			}
			suppressed(tenant, d.ID, recipientNotContactable)
		}
		otherTenant, _, other, _ := fresh()
		d, e := other.Queue(ctx, command(otherTenant, subject, PurposeSecurity))
		if e != nil {
			t.Fatal(e)
		}
		suppressed(otherTenant, d.ID, recipientNotContactable)
		c := command(tenant, subject, PurposeSecurity)
		c.Country = "NG"
		d, e = s.Queue(ctx, c)
		if e != nil {
			t.Fatal(e)
		}
		if e = s.Process(ctx, tenant, d.ID); e != nil || p.calls.Load() != 1 {
			t.Fatal("global own identity not contactable in supported selected country", e)
		}
	})
	t.Run("enqueue_rechecks_after_insert_wait", func(t *testing.T) {
		tenant, subject, s, p := fresh()
		deadline := dbnow().Add(2 * time.Second)
		deletion(subject, "SCHEDULED", deadline)
		lock, e := owner.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer lock.Rollback(ctx)
		if _, e = lock.Exec(ctx, "LOCK TABLE notification.deliveries IN ACCESS EXCLUSIVE MODE"); e != nil {
			t.Fatal(e)
		}
		result := make(chan error, 1)
		var d Delivery
		go func() { var e error; d, e = s.Queue(ctx, command(tenant, subject, PurposeSecurity)); result <- e }()
		waitBlocked("notification216-repository")
		waitUntil(deadline.Add(20 * time.Millisecond))
		if e = lock.Rollback(ctx); e != nil {
			t.Fatal(e)
		}
		await(result)
		suppressed(tenant, d.ID, recipientNotContactable)
		if p.calls.Load() != 0 {
			t.Fatal("enqueue wait dispatched")
		}
	})
	t.Run("dispatch_rechecks_after_geo_lock_and_due_clock", func(t *testing.T) {
		tenant, subject, s, p := fresh()
		d, e := s.Queue(ctx, command(tenant, subject, PurposeSecurity))
		if e != nil {
			t.Fatal(e)
		}
		deadline := dbnow().Add(2 * time.Second)
		deletion(subject, "SCHEDULED", deadline)
		lock, e := owner.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer lock.Rollback(ctx)
		if _, e = lock.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('commercialgeo:'||$1,0))`, tenant); e != nil {
			t.Fatal(e)
		}
		result := make(chan error, 1)
		go func() { result <- s.Process(ctx, tenant, d.ID) }()
		waitBlocked("notification216-authority")
		waitUntil(deadline.Add(20 * time.Millisecond))
		if e = lock.Rollback(ctx); e != nil {
			t.Fatal(e)
		}
		await(result)
		suppressed(tenant, d.ID, recipientNotContactable)
		if p.calls.Load() != 0 {
			t.Fatal("stale pre-wait decision dispatched")
		}
	})
	t.Run("source_outage_and_grant_revocation_retain_retryable_queue", func(t *testing.T) {
		tenant, subject, s, p := fresh()
		d, e := s.Queue(ctx, command(tenant, subject, PurposeSecurity))
		if e != nil {
			t.Fatal(e)
		}
		exec("REVOKE EXECUTE ON FUNCTION identity.notification_subject_is_contactable(text,text,text) FROM planext4u_notification_runtime")
		if e = guard.Ready(ctx); e == nil {
			t.Fatal("grant loss passed readiness")
		}
		cfg, e := pgxpool.ParseConfig(raw)
		if e != nil {
			t.Fatal(e)
		}
		if ready, close, e := ConfigurePostgresContactability(ctx, cfg, s, true); e == nil || ready != nil || close != nil {
			t.Fatal("grant outage did not eagerly reject runtime configuration")
		}

		if _, e = s.Queue(ctx, command(tenant, subject, PurposeSecurity)); !errors.Is(e, ErrAuthorityUnavailable) {
			t.Fatal("enqueue grant outage did not fail closed", e)
		}
		if e = s.Process(ctx, tenant, d.ID); !errors.Is(e, ErrAuthorityUnavailable) {
			t.Fatal("dispatch grant outage did not fail closed", e)
		}
		v, e := repo.Delivery(ctx, tenant, d.ID)
		if e != nil || v.Status != DeliveryQueued || v.LastErrorCode != "NOTIFICATION_AUTHORITY_UNAVAILABLE" || p.calls.Load() != 0 {
			t.Fatal("outage lost queue or dispatched", e)
		}
		exec("GRANT EXECUTE ON FUNCTION identity.notification_subject_is_contactable(text,text,text) TO planext4u_notification_runtime")
		var retryAt time.Time
		if e := owner.QueryRow(ctx, `SELECT next_attempt_at FROM notification.deliveries WHERE tenant_id=$1 AND id=$2`,
			tenant, d.ID).Scan(&retryAt); e != nil {
			t.Fatal("could not read the durable retry deadline", e)
		}
		waitUntil(retryAt)
		if e = s.Process(ctx, tenant, d.ID); e != nil || p.calls.Load() != 1 {
			t.Fatal("queue did not recover when the retry became due", e)
		}
		s.SetContactabilityGuard(nil)
		if _, e = s.Queue(ctx, command(tenant, subject, PurposeSecurity)); !errors.Is(e, ErrAuthorityUnavailable) {
			t.Fatal("nil authority allowed", e)
		}
	})
	t.Run("fcm_rechecks_after_token_wait_and_binds_actual_device_owner", func(t *testing.T) {
		tenant, subject, s, _ := fresh()
		device, e := s.RegisterDevice(ctx, tenant, "IN", subject, "synthetic-device", DeviceIOS, "en", strings.Repeat("synthetic", 6))
		if e != nil {
			t.Fatal(e)
		}
		_, e = s.PublishTemplate(ctx, Template{TenantID: tenant, Country: "IN", Key: "contact-push", Version: 1, Locale: "en", Channel: ChannelPush, Subject: "Synthetic", Body: "Synthetic", Variables: []string{}})
		if e != nil {
			t.Fatal(e)
		}
		tokens := &contactTokens{started: make(chan struct{}), release: make(chan struct{})}
		transport := &contactTransport{}
		fcm, e := newFCMProvider("synthetic-project", repo, tokens, &http.Client{Transport: transport}, "https://fcm.example.invalid")
		if e != nil {
			t.Fatal(e)
		}
		s.providers[ChannelPush] = fcm
		c := command(tenant, subject, PurposeSecurity)
		c.Channel = ChannelPush
		c.TemplateKey = "contact-push"
		c.RecipientRef = device.ID
		d, e := s.Queue(ctx, c)
		if e != nil {
			t.Fatal(e)
		}
		deadline := dbnow().Add(2 * time.Second)
		deletion(subject, "SCHEDULED", deadline)
		result := make(chan error, 1)
		go func() { result <- s.Process(ctx, tenant, d.ID) }()
		select {
		case <-tokens.started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		waitUntil(deadline.Add(20 * time.Millisecond))
		close(tokens.release)
		await(result)
		suppressed(tenant, d.ID, recipientNotContactable)
		if transport.calls.Load() != 0 {
			t.Fatal("FCM started after token wait crossed deletion")
		}
		// The submitted subject may not borrow another subject's endpoint.
		own2 := uuid.NewString()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'local',$1,clock_timestamp())`, own2, tenant)
		c = command(tenant, own2, PurposeSecurity)
		c.Channel = ChannelPush
		c.TemplateKey = "contact-push"
		c.RecipientRef = device.ID
		d, e = s.Queue(ctx, c)
		if e != nil {
			t.Fatal(e)
		}
		// Already-resolved synthetic credentials need no second channel handshake.
		fixed, e := newFCMProvider("synthetic-project", repo, contactFixedTokenSource{}, &http.Client{Transport: transport}, "https://fcm.example.invalid")
		if e != nil {
			t.Fatal(e)
		}
		s.providers[ChannelPush] = fixed
		if e = s.Process(ctx, tenant, d.ID); e != nil {
			t.Fatal(e)
		}
		suppressed(tenant, d.ID, "RECIPIENT_SCOPE_MISMATCH")
	})

	t.Run("fcm_refreshes_current_endpoint_after_oauth", func(t *testing.T) {
		for _, change := range []string{"UNREGISTER", "COUNTRY", "ROTATE", "LOOKUP_OUTAGE"} {
			t.Run(change, func(t *testing.T) {
				tenant, subject, s, _ := fresh()
				originalToken := strings.Repeat("original-synthetic", 3)
				currentToken := strings.Repeat("rotated-synthetic", 3)
				device, e := s.RegisterDevice(ctx, tenant, "IN", subject, "synthetic-current-device", DeviceIOS, "en", originalToken)
				if e != nil {
					t.Fatal(e)
				}
				_, e = s.PublishTemplate(ctx, Template{TenantID: tenant, Country: "IN", Key: "current-push", Version: 1, Locale: "en", Channel: ChannelPush, Subject: "Synthetic", Body: "Synthetic", Variables: []string{}})
				if e != nil {
					t.Fatal(e)
				}
				tokens := &contactTokens{started: make(chan struct{}), release: make(chan struct{})}
				transport := &contactTransport{}
				fcm, e := newFCMProvider("synthetic-project", repo, tokens, &http.Client{Transport: transport}, "https://fcm.example.invalid")
				if e != nil {
					t.Fatal(e)
				}
				s.providers[ChannelPush] = fcm
				c := command(tenant, subject, PurposeSecurity)
				c.Channel = ChannelPush
				c.TemplateKey = "current-push"
				c.RecipientRef = device.ID
				d, e := s.Queue(ctx, c)
				if e != nil {
					t.Fatal(e)
				}
				result := make(chan error, 1)
				go func() { result <- s.Process(ctx, tenant, d.ID) }()
				select {
				case <-tokens.started:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				switch change {
				case "UNREGISTER":
					if _, e = s.UnregisterDevice(ctx, tenant, subject, "synthetic-current-device"); e != nil {
						t.Fatal(e)
					}
				case "COUNTRY":
					if _, e = s.RegisterDevice(ctx, tenant, "NG", subject, "synthetic-current-device", DeviceIOS, "en", currentToken); e != nil {
						t.Fatal(e)
					}
				case "ROTATE":
					if _, e = s.RegisterDevice(ctx, tenant, "IN", subject, "synthetic-current-device", DeviceIOS, "en", currentToken); e != nil {
						t.Fatal(e)
					}
				case "LOOKUP_OUTAGE":
					exec("REVOKE SELECT ON notification.push_device FROM planext4u_notification_runtime")
				}
				close(tokens.release)
				select {
				case e = <-result:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if change == "LOOKUP_OUTAGE" {
					exec("GRANT SELECT ON notification.push_device TO planext4u_notification_runtime")
					if !errors.Is(e, ErrAuthorityUnavailable) {
						t.Fatal("final lookup outage became conclusive", e)
					}
					v, readErr := repo.Delivery(ctx, tenant, d.ID)
					if readErr != nil || v.Status != DeliveryQueued || v.LastErrorCode != "CONTACTABILITY_AUTHORITY_UNAVAILABLE" || transport.calls.Load() != 0 {
						t.Fatal("lookup outage dispatched or lost retryable queue", readErr)
					}
					return
				}
				if e != nil {
					t.Fatal(e)
				}
				if change == "ROTATE" {
					v, readErr := repo.Delivery(ctx, tenant, d.ID)
					if readErr != nil || v.Status != DeliverySent || transport.calls.Load() != 1 || transport.token.Load() != currentToken {
						t.Fatal("current token was not used", readErr)
					}
				} else {
					reason := "RECIPIENT_ENDPOINT_UNAVAILABLE"
					if change == "COUNTRY" {
						reason = "RECIPIENT_SCOPE_MISMATCH"
					}
					suppressed(tenant, d.ID, reason)
					if transport.calls.Load() != 0 {
						t.Fatal("stale device token dispatched")
					}
				}
			})
		}
	})

	t.Run("fcm_initial_lookup_outage_is_retryable", func(t *testing.T) {
		for _, failure := range []string{"GRANT", "DECRYPT_KEY"} {
			t.Run(failure, func(t *testing.T) {
				tenant, subject, s, _ := fresh()
				device, e := s.RegisterDevice(ctx, tenant, "IN", subject, "synthetic-first-read", DeviceIOS, "en", strings.Repeat("synthetic-token", 3))
				if e != nil {
					t.Fatal(e)
				}
				_, e = s.PublishTemplate(ctx, Template{TenantID: tenant, Country: "IN", Key: "first-push", Version: 1, Locale: "en", Channel: ChannelPush, Subject: "Synthetic", Body: "Synthetic", Variables: []string{}})
				if e != nil {
					t.Fatal(e)
				}
				transport := &contactTransport{}
				fcm, e := newFCMProvider("synthetic-project", repo, contactFixedTokenSource{}, &http.Client{Transport: transport}, "https://fcm.example.invalid")
				if e != nil {
					t.Fatal(e)
				}
				s.providers[ChannelPush] = fcm
				c := command(tenant, subject, PurposeSecurity)
				c.Channel = ChannelPush
				c.TemplateKey = "first-push"
				c.RecipientRef = device.ID
				d, e := s.Queue(ctx, c)
				if e != nil {
					t.Fatal(e)
				}
				if failure == "GRANT" {
					exec("REVOKE SELECT ON notification.push_device FROM planext4u_notification_runtime")
				} else {
					exec(`UPDATE notification.push_device SET token_key_version=99 WHERE tenant_id=$1 AND id=$2`, tenant, device.ID)
				}
				e = s.Process(ctx, tenant, d.ID)
				if failure == "GRANT" {
					exec("GRANT SELECT ON notification.push_device TO planext4u_notification_runtime")
				} else {
					exec(`UPDATE notification.push_device SET token_key_version=1 WHERE tenant_id=$1 AND id=$2`, tenant, device.ID)
				}
				if !errors.Is(e, ErrAuthorityUnavailable) {
					t.Fatal("first endpoint lookup outage became terminal", failure, e)
				}
				v, e := repo.Delivery(ctx, tenant, d.ID)
				if e != nil || v.Status != DeliveryQueued || v.LastErrorCode != "CONTACTABILITY_AUTHORITY_UNAVAILABLE" || transport.calls.Load() != 0 {
					t.Fatal("initial endpoint outage dispatched or lost retryable queue", failure, e)
				}
			})
		}
	})
	t.Run("marketing_uses_only_current_published_identity_consent_and_rechecks_push_after_oauth", func(t *testing.T) {
		tenant, subject, s, _ := fresh()
		consent := testMarketingConsentWriter(t, ctx, owner, raw, tenant, subject)
		setPolicy := func(country, version string) {
			t.Helper()
			publishTestMarketingPolicy(t, ctx, owner, tenant, country, version)
		}
		queued := func(country string, want DeliveryStatus) Delivery {
			t.Helper()
			input := command(tenant, subject, PurposeMarketing)
			input.Country = country
			d, err := s.Queue(ctx, input)
			if err != nil || d.Status != want {
				t.Fatalf("marketing admission in %s: status=%s reason=%s err=%v", country, d.Status, d.SuppressionReason, err)
			}
			return d
		}
		exec(`INSERT INTO notification.consents(tenant_id,subject_id,purpose,granted,version,updated_at)
              VALUES($1,$2,'MARKETING',true,1,clock_timestamp())`, tenant, subject)
		if _, err := s.UpdatePreference(ctx, tenant, subject, PurposeMarketing, ChannelEmail, true, 0); err != nil {
			t.Fatal(err)
		}
		setPolicy("IN", "marketing-reviewed-v1")
		suppressed(tenant, queued("IN", DeliverySuppressed).ID, "CONSENT_NOT_GRANTED")
		consent(true, "other-version")
		suppressed(tenant, queued("IN", DeliverySuppressed).ID, "CONSENT_NOT_GRANTED")
		consent(true, "marketing-reviewed-v1")
		first := queued("IN", DeliveryQueued)
		setPolicy("NG", "ng-marketing")
		suppressed(tenant, queued("NG", DeliverySuppressed).ID, "CONSENT_NOT_GRANTED")
		setPolicy("IN", "marketing-reviewed-v2")
		if err := s.Process(ctx, tenant, first.ID); err != nil {
			t.Fatal(err)
		}
		suppressed(tenant, first.ID, "CONSENT_NOT_GRANTED")

		consent(true, "marketing-reviewed-v2")
		withdrawn := queued("IN", DeliveryQueued)
		consent(false, "other-version")
		if err := s.Process(ctx, tenant, withdrawn.ID); err != nil {
			t.Fatal(err)
		}
		suppressed(tenant, withdrawn.ID, "CONSENT_NOT_GRANTED")
		consent(true, "marketing-reviewed-v2")
		revokeCheck := queued("IN", DeliveryQueued)
		exec("REVOKE EXECUTE ON FUNCTION identity.notification_marketing_consent(text,text,text) FROM planext4u_notification_runtime")
		defer exec("GRANT EXECUTE ON FUNCTION identity.notification_marketing_consent(text,text,text) TO planext4u_notification_runtime")
		if err := guard.Ready(ctx); err == nil {
			t.Fatal("revoked marketing reader passed readiness")
		}
		if err := s.Process(ctx, tenant, revokeCheck.ID); !errors.Is(err, ErrAuthorityUnavailable) {
			t.Fatal("authority outage did not leave pending delivery retryable", err)
		}
		if d, err := repo.Delivery(ctx, tenant, revokeCheck.ID); err != nil || d.Status != DeliveryQueued {
			t.Fatal("authority outage lost pending delivery", d.Status, err)
		}
		exec("GRANT EXECUTE ON FUNCTION identity.notification_marketing_consent(text,text,text) TO planext4u_notification_runtime")

		device, err := s.RegisterDevice(ctx, tenant, "IN", subject, "marketing-test-device", DeviceAndroid, "en", "marketing_test_token_value_12345")
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.PublishTemplate(ctx, Template{TenantID: tenant, Country: "IN", Key: "contact-test", Version: 1, Locale: "en", Channel: ChannelPush, Subject: "Synthetic push", Body: "Synthetic marketing test", Variables: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		input := command(tenant, subject, PurposeMarketing)
		input.Channel, input.RecipientRef = ChannelPush, device.ID
		if _, err = s.UpdatePreference(ctx, tenant, subject, PurposeMarketing, ChannelPush, true, 0); err != nil {
			t.Fatal(err)
		}
		tokens, transport := &contactTokens{started: make(chan struct{}), release: make(chan struct{})}, &contactTransport{}
		push, err := newFCMProvider("planext4u-staging", repo, tokens, &http.Client{Transport: transport}, "http://provider.invalid")
		if err != nil {
			t.Fatal(err)
		}
		s.providers[ChannelPush] = push
		d, err := s.Queue(ctx, input)
		if err != nil || d.Status != DeliveryQueued {
			t.Fatal("valid consent and enabled push preference could not queue", d.Status, err)
		}
		result := make(chan error, 1)
		go func() { result <- s.Process(ctx, tenant, d.ID) }()
		select {
		case <-tokens.started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if _, err = s.UpdatePreference(ctx, tenant, subject, PurposeMarketing, ChannelPush, false, 1); err != nil {
			close(tokens.release)
			t.Fatal(err)
		}
		close(tokens.release)
		await(result)
		suppressed(tenant, d.ID, "PREFERENCE_DISABLED")
		if transport.calls.Load() != 0 {
			t.Fatal("push preference changed during OAuth but provider transport ran")
		}
		if _, err = s.UpdatePreference(ctx, tenant, subject, PurposeMarketing, ChannelPush, true, 2); err != nil {
			t.Fatal(err)
		}
		push, err = newFCMProvider("planext4u-staging", repo, staticAccessToken("mock-token-value-at-least-20-characters"), &http.Client{Transport: transport}, "http://provider.invalid")
		if err != nil {
			t.Fatal(err)
		}
		s.providers[ChannelPush] = push
		input.IdempotencyKey = uuid.NewString()
		d, err = s.Queue(ctx, input)
		if err != nil || d.Status != DeliveryQueued {
			t.Fatal("latest consent and preference did not queue again", d.Status, err)
		}
		if err = s.Process(ctx, tenant, d.ID); err != nil || transport.calls.Load() != 1 {
			t.Fatal("admitted push did not reach the synthetic provider exactly once", err)
		}
		var narrow bool
		err = owner.QueryRow(ctx, `SELECT NOT has_table_privilege('planext4u_notification_runtime','identity.consent_evidence','SELECT')
          AND NOT has_table_privilege('planext4u_notification_runtime','configuration.snapshots','SELECT')
          AND NOT has_function_privilege('planext4u_admin_runtime','identity.notification_marketing_consent(text,text,text)','EXECUTE')`).Scan(&narrow)
		if err != nil || !narrow {
			t.Fatal("consent reader exposed foreign data or widened permissions", err)
		}
	})
	t.Run("authority_metadata_is_narrow_and_old_sql_remains_explicitly_compatible", func(t *testing.T) {
		if e := guard.LegacyReady(ctx); e == nil {
			t.Fatal("OFF downgrade accepted after18")
		}
		cfg, e := pgxpool.ParseConfig(raw)
		if e != nil {
			t.Fatal(e)
		}
		probe, _ := NewService(repo, map[Channel]Provider{}, time.Now)
		if ready, close, e := ConfigurePostgresContactability(ctx, cfg, probe, false); e == nil || ready != nil || close != nil {
			t.Fatal("OFF installed18 did not eagerly reject startup")
		}
		ready, close, e := ConfigurePostgresContactability(ctx, cfg, probe, true)
		if e != nil || ready == nil || close == nil {
			t.Fatal("ON authority configuration failed", e)
		}
		if e = ready(ctx); e != nil {
			t.Fatal(e)
		}
		close()

		var narrow bool
		e = owner.QueryRow(ctx, `SELECT p.prosecdef AND p.provolatile='v' AND p.proconfig@>ARRAY['search_path=pg_catalog'] AND NOT EXISTS(SELECT 1 FROM aclexplode(COALESCE(p.proacl,acldefault('f',p.proowner)))a WHERE a.grantee=0 AND a.privilege_type='EXECUTE') AND NOT has_table_privilege('planext4u_notification_runtime','identity.sessions','SELECT') AND NOT has_table_privilege('planext4u_notification_runtime','identity.account_deletion_requests','SELECT') FROM pg_proc p WHERE p.oid='identity.notification_subject_is_contactable(text,text,text)'::regprocedure`).Scan(&narrow)
		if e != nil || !narrow {
			t.Fatal("new authority broadened raw identity access", e)
		}
		tenant, subject, current, p := fresh()
		exec("DROP FUNCTION identity.notification_subject_is_contactable(text,text,text)")
		sql, e := os.ReadFile(migrationRoot + "/identity/000018_notification_contactability.up.sql")
		if e != nil {
			t.Fatal(e)
		}
		defer exec(string(sql))
		if e = guard.LegacyReady(ctx); e != nil {
			t.Fatal("215 OFF compatibility required missing18", e)
		}
		if e = guard.Ready(ctx); e == nil {
			t.Fatal("missing schema passed ON readiness")
		}
		if _, e = current.Queue(ctx, command(tenant, subject, PurposeSecurity)); !errors.Is(e, ErrAuthorityUnavailable) {
			t.Fatal("missing schema allowed current enqueue", e)
		}

		if ready, close, e := ConfigurePostgresContactability(ctx, cfg, current, true); e == nil || ready != nil || close != nil {
			t.Fatal("missing18 did not eagerly reject ON startup")
		}
		legacy, _ := NewService(repo, map[Channel]Provider{ChannelEmail: p}, time.Now)
		legacyReady, legacyClose, e := ConfigurePostgresContactability(ctx, cfg, legacy, false)
		if e != nil || legacyReady == nil || legacyClose == nil {
			t.Fatal("explicit215 OFF configuration failed", e)
		}
		defer legacyClose()

		d, e := legacy.Queue(ctx, command(tenant, subject, PurposeSecurity))
		if e != nil {
			t.Fatal(e)
		}
		if e = legacy.Process(ctx, tenant, d.ID); e != nil || p.calls.Load() != 1 {
			t.Fatal("OFF215 compatibility changed", e)
		}
	})
	t.Run("already_started_provider_effect_is_not_falsely_cancelled", func(t *testing.T) {
		tenant, subject, s, p := fresh()
		d, e := s.Queue(ctx, command(tenant, subject, PurposeSecurity))
		if e != nil {
			t.Fatal(e)
		}
		deadline := dbnow().Add(2 * time.Second)
		deletion(subject, "SCHEDULED", deadline)
		p.started = make(chan struct{})
		p.release = make(chan struct{})
		result := make(chan error, 1)
		go func() { result <- s.Process(ctx, tenant, d.ID) }()
		select {
		case <-p.started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		waitUntil(deadline.Add(20 * time.Millisecond))
		close(p.release)
		await(result)
		v, e := repo.Delivery(ctx, tenant, d.ID)
		if e != nil || v.Status != DeliverySent || p.calls.Load() != 1 {
			t.Fatal("real in-flight acknowledgement was falsely suppressed", e)
		}
		later, e := s.Queue(ctx, command(tenant, subject, PurposeSecurity))
		if e != nil {
			t.Fatal(e)
		}
		suppressed(tenant, later.ID, recipientNotContactable)
		if e = s.Process(ctx, tenant, d.ID); e != nil || p.calls.Load() != 1 {
			t.Fatal("sent replay dispatched again", e)
		}
	})
}

type contactFixedTokenSource struct{}

func (contactFixedTokenSource) AccessToken(context.Context, string) (string, error) {
	return strings.Repeat("synthetic", 5), nil
}

func publishTestMarketingPolicy(t *testing.T, ctx context.Context, owner *pgxpool.Pool, tenant, country, version string) {
	t.Helper()
	_, err := owner.Exec(ctx, `
        INSERT INTO configuration.snapshots(tenant_id,country,revision,document,published_at)
        SELECT $1::text::uuid,$2::text,1,jsonb_build_object('tenant_id',$1::text,'country',$2::text,'consent_policies',
            jsonb_build_array(jsonb_build_object('purpose','MARKETING','policy_version',$3::text,'required',false))),clock_timestamp()
        ON CONFLICT(tenant_id,country) DO UPDATE SET revision=configuration.snapshots.revision+1,
            document=excluded.document,published_at=excluded.published_at
    `, tenant, country, version)
	if err != nil {
		t.Fatal(err)
	}
}

func testMarketingConsentWriter(t *testing.T, ctx context.Context, owner *pgxpool.Pool, url, tenant, subject string) func(bool, string) {
	t.Helper()
	session := uuid.NewString()
	_, err := owner.Exec(ctx, `
        WITH profile AS (
        INSERT INTO identity.profiles(identity_id,updated_at) VALUES($2,clock_timestamp()) RETURNING identity_id
    ), access_role AS (
        INSERT INTO identity.identity_roles(identity_id,role,granted_at)
        SELECT identity_id,'CUSTOMER',clock_timestamp() FROM profile
    )
    INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at)
        VALUES($1,$2,$3,'IN','fixture-device','fixture-device-reference',clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp())
    `, session, subject, tenant)
	if err != nil {
		t.Fatal(err)
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE planext4u_identity_runtime")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	identityRepo, err := identity.NewPostgresRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	trusted := identity.TrustedIdentity{Subject: subject, TenantID: tenant, Country: "IN", Session: session}
	return func(granted bool, version string) {
		t.Helper()
		_, err := identityRepo.RecordTrustedConsent(ctx, trusted, identity.Consent{
			EvidenceID: uuid.NewString(), Purpose: identity.ConsentMarketing, PolicyVersion: version, Granted: granted,
		}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
	}
}
