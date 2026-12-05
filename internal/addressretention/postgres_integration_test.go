//go:build integration

package addressretention

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresSavedAddressRetentionReadOnlyScopedDependencies(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADDRESS_RETENTION_DATABASE_TEST_URL")
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	service, err := NewService(owner)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	limited, _ := NewService(integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_runtime"))
	if err = limited.Ready(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("readiness accepted unavailable cross-owner sources: %v", err)
	}
	scope := AddressScope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString(), AddressID: uuid.NewString()}
	otherTenant, otherCustomer, otherAddress := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,postal_code,locality,active,revision,created_at,updated_at)
		VALUES ($1,$2,'IN',$3,'Synthetic private street','600001','Synthetic locality',true,4,now(),now()),
		($4,$2,'IN',$3,'Synthetic inactive record','600001','Synthetic locality',false,2,now(),now())`,
		scope.AddressID, scope.TenantID, scope.CustomerID, otherAddress)
	guard := func(ctx context.Context, tx pgx.Tx, _ AddressScope) (Authority, error) {
		var readOnly string
		if err := tx.QueryRow(ctx, `SHOW transaction_read_only`).Scan(&readOnly); err != nil {
			return Authority{}, err
		}
		if readOnly != "on" {
			return Authority{}, ErrForbidden
		}
		return Authority{DeletionEffective: true, HoldActive: true, PolicyDecision: PolicyRetain}, nil
	}
	if _, err = service.Assess(ctx, scope, nil); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unguarded source read: %v", err)
	}
	if _, err = service.Assess(ctx, scope, func(context.Context, pgx.Tx, AddressScope) (Authority, error) {
		return Authority{}, ErrForbidden
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("denied source read: %v", err)
	}
	for _, cross := range []AddressScope{
		{TenantID: otherTenant, Country: "IN", CustomerID: scope.CustomerID, AddressID: scope.AddressID},
		{TenantID: scope.TenantID, Country: "NG", CustomerID: scope.CustomerID, AddressID: scope.AddressID},
		{TenantID: scope.TenantID, Country: "IN", CustomerID: otherCustomer, AddressID: scope.AddressID},
		{TenantID: scope.TenantID, Country: "IN", CustomerID: scope.CustomerID, AddressID: uuid.NewString()},
	} {
		if _, err = service.Assess(ctx, cross, guard); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign address exposed: %v", err)
		}
	}
	if _, err = service.Assess(ctx, scope, func(ctx context.Context, tx pgx.Tx, in AddressScope) (Authority, error) {
		_, err := tx.Exec(ctx, `DELETE FROM commerce.customer_addresses WHERE id=$1`, in.AddressID)
		return Authority{}, err
	}); err == nil {
		t.Fatal("guard wrote inside the read-only transaction")
	} else {
		var e *pgconn.PgError
		if !errors.As(err, &e) || e.Code != "25006" {
			t.Fatalf("read-only protection failed: %v", err)
		}
	}

	const insertQuote = `INSERT INTO commerce.checkout_quotes(id,tenant_id,country,customer_identity_id,cart_id,cart_revision,pricing_policy_version,request_fingerprint,snapshot,created_at,expires_at)
		VALUES (gen_random_uuid(),$1,$2,$3,gen_random_uuid(),1,'v1',$4,jsonb_build_object('address',jsonb_build_object('id',$5::text)),now(),now()+interval '1 hour')`
	digest := strings.Repeat("a", 64)
	exec(insertQuote, otherTenant, "IN", scope.CustomerID, digest, scope.AddressID)
	exec(insertQuote, scope.TenantID, "NG", scope.CustomerID, digest, scope.AddressID)
	exec(insertQuote, scope.TenantID, "IN", otherCustomer, digest, scope.AddressID)
	got, err := service.Assess(ctx, scope, guard)
	if err != nil || got.ExecutionEnabled || len(got.ObservedReferences) != 0 || len(got.TruncatedSources) != 0 ||
		!got.AddressActive || got.AddressRevision != 4 || got.ObservedAt.IsZero() || !got.HoldActive || !got.DeletionEffective || got.PolicyDecision != PolicyRetain {
		t.Fatalf("scope or hold drift: %+v, %v", got, err)
	}

	// Production JSON paths are represented by independent synthetic owner rows.
	exec(insertQuote, scope.TenantID, "IN", scope.CustomerID, digest, scope.AddressID)
	exec(`INSERT INTO commerce.checkout_commands(tenant_id,country,customer_identity_id,command_type,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES($1,'IN',$2,'ADDRESS_CREATE','address-create-synthetic',$3,jsonb_build_object('id',$4::text,'line1','Synthetic saved street'),now())`, scope.TenantID, scope.CustomerID, digest, scope.AddressID)
	exec(`INSERT INTO commerce.checkout_place_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,authorized_terms,next_attempt_at,created_at,updated_at)
		VALUES(gen_random_uuid(),$1,'IN',$2,'checkout-intent-synthetic',$3,jsonb_build_object('Quote',jsonb_build_object('address',jsonb_build_object('id',$4::text))),now(),now(),now())`, scope.TenantID, scope.CustomerID, digest, scope.AddressID)
	orderID := uuid.NewString()
	exec(`INSERT INTO ordering.orders(id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,allowed_actions,created_at,updated_at)
		VALUES ($1,$2,'IN',$3,1,'COMPLETED',jsonb_build_object('address',jsonb_build_object('address_id',$4::text)),'{}',now(),now()),
		(gen_random_uuid(),$2,'IN',$3,1,'PLACED',jsonb_build_object('address',jsonb_build_object('address_id',$4::text)),'{}',now(),now())`, orderID, scope.TenantID, scope.CustomerID, scope.AddressID)
	exec(`INSERT INTO ordering.delivery_proofs(order_id,policy_version,otp_verified) VALUES($1,'v1',true)`, orderID)
	exec(`INSERT INTO ordering.idempotency_records(tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES($1,'IN',$2,'order-replay-synthetic',$3,jsonb_build_object('snapshot',jsonb_build_object('address',jsonb_build_object('address_id',$4::text))),now())`, scope.TenantID, scope.CustomerID, digest, scope.AddressID)
	bookingID, provider, offering, slot, hold := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO booking.offerings(id,tenant_id,country,provider_id,category_id,name,summary,duration_minutes,price_minor,advance_minor,currency,payment_mode,cancellation_policy_ref,reschedule_policy_ref,created_at,updated_at,provider_name)
		VALUES($1,$2,'IN',$3,gen_random_uuid(),'Synthetic service','Synthetic summary',60,1000,1000,'INR','FULL','v1','v1',now(),now(),'Synthetic provider')`, offering, scope.TenantID, provider)
	exec(`INSERT INTO booking.slots(id,offering_id,provider_id,starts_at,ends_at,timezone,capacity,buffer_minutes,policy_version,provider_revision)
		VALUES($1,$2,$3,now()+interval '1 hour',now()+interval '2 hours','Asia/Kolkata',1,0,'v1',1)`, slot, offering, provider)
	exec(`INSERT INTO booking.slot_holds(id,tenant_id,country,customer_identity_id,slot_id,status,expires_at,created_at)
		VALUES($1,$2,'IN',$3,$4,'CONSUMED',now()+interval '1 hour',now())`, hold, scope.TenantID, scope.CustomerID, slot)
	exec(`INSERT INTO booking.creation_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,hold_id,slot_id,authorized_terms,state,created_at,updated_at)
		VALUES($1,$2,'IN',$3,'booking-intent-synthetic',$4,$5,$6,jsonb_build_object('Address',jsonb_build_object('address_id',$7::text)),'COMPLETED',now(),now())`, bookingID, scope.TenantID, scope.CustomerID, digest, hold, slot, scope.AddressID)
	exec(`INSERT INTO booking.bookings(id,tenant_id,country,customer_identity_id,provider_id,offering_id,slot_id,revision,status,offering_snapshot,slot_snapshot,price_minor,amount_due_minor,currency,payment_id,allowed_actions,created_at,updated_at,payment_snapshot,payment_expires_at,service_address)
		VALUES($1,$2,'IN',$3,$4,$5,$6,1,'COMPLETED','{}','{}',1000,1000,'INR',gen_random_uuid(),'{}',now(),now(),'{}',now()+interval '1 hour',jsonb_build_object('address_id',$7::text))`, bookingID, scope.TenantID, scope.CustomerID, provider, offering, slot, scope.AddressID)
	exec(`INSERT INTO booking.completion_evidence(booking_id,photo_asset_id,submitted_by,captured_at) VALUES($1,gen_random_uuid(),$2,now())`, bookingID, provider)
	exec(`INSERT INTO booking.idempotency_records(tenant_id,country,subject_id,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES($1,'IN',$2,'booking-replay-synthetic',$3,jsonb_build_object('service_address',jsonb_build_object('address_id',$4::text)),now())`, scope.TenantID, scope.CustomerID, digest, scope.AddressID)
	want := []string{"BOOKING_COMPLETION_EVIDENCE", "BOOKING_INTENT", "BOOKING_REPLAY", "BOOKING_SNAPSHOT", "CHECKOUT_INTENT", "CHECKOUT_QUOTE", "CHECKOUT_REPLAY", "ORDER_DELIVERY_PROOF", "ORDER_REPLAY", "ORDER_SNAPSHOT"}
	got, err = service.Assess(ctx, scope, guard)
	if err != nil || !slices.Equal(got.ObservedReferences, want) || len(got.TruncatedSources) != 0 || got.ExecutionEnabled {
		t.Fatalf("missed retained dependencies: %+v, %v", got, err)
	}

	// Older references can fall outside a bounded observation and must never be
	// confused with proof that the address has no historical dependencies.
	exec(`INSERT INTO commerce.checkout_quotes(id,tenant_id,country,customer_identity_id,cart_id,cart_revision,pricing_policy_version,request_fingerprint,snapshot,created_at,expires_at)
		SELECT gen_random_uuid(),$1,'IN',$2,gen_random_uuid(),1,'v1',$3,'{}',now()+interval '1 minute',now()+interval '1 hour'
		FROM generate_series(1,$4)`, scope.TenantID, scope.CustomerID, digest, perSourceLimit+1)
	got, err = service.Assess(ctx, scope, guard)
	if err != nil || !slices.Equal(got.TruncatedSources, []string{"CHECKOUT_QUOTE"}) || slices.Contains(got.ObservedReferences, "CHECKOUT_QUOTE") || got.ExecutionEnabled {
		t.Fatalf("bounded observation was presented as complete: %+v, %v", got, err)
	}
	inactive := scope
	inactive.AddressID = otherAddress
	got, err = service.Assess(ctx, inactive, guard)
	if err != nil || got.AddressActive || got.AddressRevision != 2 || len(got.ObservedReferences) != 0 || got.ExecutionEnabled {
		t.Fatalf("inactive or standalone address scope drift: %+v, %v", got, err)
	}

	// A transaction created before a policy lock wait must observe source
	// changes committed before its trusted guard releases the wait.
	concurrent := AddressScope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: otherCustomer, AddressID: uuid.NewString()}
	exec(`INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,postal_code,locality,created_at,updated_at)
		VALUES($1,$2,$3,$4,'Synthetic race address','600001','Synthetic locality',now(),now())`, concurrent.AddressID, concurrent.TenantID, concurrent.Country, concurrent.CustomerID)
	writer, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	lockKey := "erasure-registry:" + concurrent.TenantID
	if _, err = writer.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
		t.Fatal(err)
	}
	type observation struct {
		value Assessment
		err   error
	}
	started, finished := make(chan struct{}), make(chan observation, 1)
	go func() {
		value, err := service.Assess(ctx, concurrent, func(ctx context.Context, tx pgx.Tx, input AddressScope) (Authority, error) {
			if input != concurrent {
				return Authority{}, ErrForbidden
			}
			close(started)
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, lockKey); err != nil {
				return Authority{}, err
			}
			return Authority{DeletionEffective: true, PolicyDecision: PolicyReview}, nil
		})
		finished <- observation{value, err}
	}()
	select {
	case early := <-finished:
		t.Fatalf("observation bypassed the authority guard: %+v", early)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-started:
	}
	if _, err = writer.Exec(ctx, insertQuote, concurrent.TenantID, concurrent.Country, concurrent.CustomerID, digest, concurrent.AddressID); err != nil {
		t.Fatal(err)
	}
	if err = writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case result := <-finished:
		if result.err != nil || !slices.Equal(result.value.ObservedReferences, []string{"CHECKOUT_QUOTE"}) || result.value.PolicyDecision != PolicyReview || result.value.ExecutionEnabled {
			t.Fatalf("authority wait yielded a stale or executable observation: %+v", result)
		}
	}
}
