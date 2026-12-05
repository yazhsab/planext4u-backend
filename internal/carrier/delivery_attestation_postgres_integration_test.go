//go:build integration

package carrier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

type attestationFixtureCustody struct{}

func (attestationFixtureCustody) VerifyPrepaidStandard(_ context.Context, _ pgx.Tx, request CustodyRequest) (VerifiedCustody, error) {
	return VerifiedCustody{Request: request, FulfillmentMode: "STANDARD", OrderingState: "READY_FOR_HANDOVER",
		PaymentID: uuid.NewString(), PaymentMethod: "RAZORPAY", PaymentState: "CAPTURED",
		Currency: "INR", OrderTotalMinor: 12000, CapturedMinor: 12000, AuthorizationHash: strings.Repeat("c", 64)}, nil
}

func TestPostgresCarrierDeliveryAttestationRequiresIsolatedSignedWriterAndSurvivesRestart(t *testing.T) {
	const env = "CARRIER_DELIVERY_ATTESTATION_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("carrier signature fixture requires disposable local PostgreSQL")
		}
	}
	ctx, root := integrationfixture.DatabaseBeforeVersion(t, env, "fulfillment", 37)
	normal := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	dedicated := integrationfixture.RuntimePool(t, ctx, root, "planext4u_carrier_callback_runtime")
	orderOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_owner")
	orderRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_runtime")
	fulfillmentOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_owner")
	account := Authority{ID: "attestation-synthetic-carrier", GenerationID: uuid.NewString(),
		TenantID: uuid.NewString(), Country: "IN", SigningKey: []byte("isolated-carrier-delivery-signature-key")}
	config := Config{Enabled: true, Authorities: []Authority{account}}
	svc, err := New(config, normal, attestationFixtureCustody{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	attester, err := NewDeliveryAttester(config, dedicated, time.Now)
	if err != nil || attester.Ready(ctx) != nil {
		t.Fatalf("isolated carrier callback is not ready: %v", err)
	}
	wrongRole, err := NewDeliveryAttester(config, normal, time.Now)
	if err != nil || !errors.Is(wrongRole.Ready(ctx), ErrUnavailable) {
		t.Fatal("shared Fulfillment runtime qualifies as the isolated writer")
	}
	disabled, err := NewDeliveryAttester(Config{}, nil, nil)
	if err != nil || !errors.Is(disabled.AttestDelivered(ctx, SignedCallback{}), ErrDisabled) {
		t.Fatal("dedicated attestation did not default off")
	}

	sign := func(event Event, signed time.Time) SignedCallback {
		t.Helper()
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		issuedAt := signed.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
		return SignedCallback{AuthorityID: account.ID, GenerationID: account.GenerationID,
			IssuedAt: issuedAt, Signature: SignCallback(account.SigningKey, account.ID, account.GenerationID, issuedAt, raw), Body: raw}
	}
	create := func() (ShipmentScope, Event, time.Time) {
		t.Helper()
		scope := ShipmentScope{TenantID: account.TenantID, Country: account.Country, CustomerID: uuid.NewString(),
			VendorID: uuid.NewString(), OrderID: uuid.NewString(), ShipmentID: uuid.NewString()}
		consignment := "synthetic-" + uuid.NewString()
		binding, err := svc.Bind(ctx, CustodyRequest{Scope: scope, ExpectedRevision: 7, AuthorityID: account.ID,
			GenerationID: account.GenerationID, ConsignmentReference: consignment})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		custody := Event{BindingID: binding.BindingID, ConsignmentReference: consignment, EventID: "custody-" + uuid.NewString(),
			Sequence: 1, Stage: StageCustodyAccepted, OccurredAt: now.Format(time.RFC3339Nano)}
		if result, err := svc.ApplyCallback(ctx, sign(custody, now)); err != nil || result.State != StateInCustody {
			t.Fatalf("canonical custody callback: %v", err)
		}
		now = time.Now().UTC().Truncate(time.Microsecond)
		delivery := Event{BindingID: binding.BindingID, ConsignmentReference: consignment, EventID: "delivery-" + uuid.NewString(),
			Sequence: 2, Stage: StageDelivered, OccurredAt: now.Format(time.RFC3339Nano), ProofReference: "proof-" + uuid.NewString(),
			ProofSHA256: strings.Repeat("d", 64)}
		return scope, delivery, now
	}
	const read = `SELECT ordering_revision,body_sha256,proof_sha256,consignment_reference,bound_at,occurred_at
		FROM fulfillment.read_attested_carrier_product_delivery($1,$2,$3,$4,$5,$6,$7,$8)`
	readArgs := func(scope ShipmentScope, event Event) []any {
		return []any{scope.TenantID, scope.Country, scope.CustomerID, scope.VendorID, scope.OrderID, scope.ShipmentID, event.BindingID, event.EventID}
	}
	check := func(pool *pgxpool.Pool, scope ShipmentScope, event Event, want string) {
		t.Helper()
		var revision int64
		var body, proof, consignment string
		var boundAt, occurredAt time.Time
		err := pool.QueryRow(ctx, read, readArgs(scope, event)...).Scan(&revision, &body, &proof, &consignment, &boundAt, &occurredAt)
		if want == "" {
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("scope without current attestation supplied Ordering proof: %v", err)
			}
		} else if err != nil || revision != 7 || body != want || proof != event.ProofSHA256 || consignment != event.ConsignmentReference ||
			boundAt.IsZero() || boundAt.After(occurredAt) || occurredAt.UTC().Format(time.RFC3339Nano) != event.OccurredAt {
			t.Fatalf("restricted Ordering attestation: revision=%d err=%v", revision, err)
		}
	}

	scope, event, now := create()
	callback := sign(event, now)
	rawDigest := sha256.Sum256(callback.Body)
	body := hex.EncodeToString(rawDigest[:])
	const forgeObservation = `INSERT INTO fulfillment.carrier_product_events(binding_id,authority_id,generation_id,event_id,sequence,
		stage,occurred_at,issued_at,observed_at,body_sha256,proof_reference,proof_sha256)
		VALUES($1,$2,$3,$4,2,'DELIVERED',$5,$5,$5,$6,$7,$8)`
	if _, err := normal.Exec(ctx, forgeObservation, event.BindingID, account.ID, account.GenerationID, event.EventID, now, body,
		event.ProofReference, event.ProofSHA256); err != nil {
		t.Fatalf("normal runtime should be able to write an unauthenticated observation fixture: %v", err)
	}
	check(orderOwner, scope, event, "")
	const mint = `SELECT fulfillment.attest_signed_carrier_product_delivery($1,'IN',$2,$3,$4,$5,$6,2,$7,$7,$8,$9,$10,$11)`
	if _, err := normal.Exec(ctx, mint, account.TenantID, event.BindingID, account.ID, account.GenerationID, event.ConsignmentReference,
		event.EventID, now, body, event.ProofReference, event.ProofSHA256, strings.Repeat("a", 64)); err == nil {
		t.Fatal("normal Fulfillment runtime could authenticate its own forged event")
	}
	if _, err := normal.Exec(ctx, `INSERT INTO fulfillment.carrier_signed_delivery_attestations VALUES($1,2,$2,$2,$3)`,
		event.BindingID, now, strings.Repeat("a", 64)); err == nil {
		t.Fatal("normal Fulfillment runtime can directly mint a signed witness")
	}
	if _, err := orderRuntime.Exec(ctx, read, readArgs(scope, event)...); err == nil {
		t.Fatal("ordinary Ordering runtime can call the private owner reader")
	}
	if _, err := dedicated.Exec(ctx, `SELECT binding_id FROM fulfillment.carrier_signed_delivery_attestations`); err == nil {
		t.Fatal("dedicated callback runtime can inspect stored witnesses")
	}

	tampered := callback
	tampered.Signature = strings.Repeat("a", 64)
	if err := attester.AttestDelivered(ctx, tampered); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("tampered signature supplied durable evidence: %v", err)
	}
	changed := event
	changed.ProofSHA256 = strings.Repeat("e", 64)
	if err := attester.AttestDelivered(ctx, sign(changed, now)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("changed proof attested against a different observation: %v", err)
	}
	check(orderOwner, scope, event, "")
	if err := attester.AttestDelivered(ctx, callback); err != nil {
		t.Fatalf("exact original signed callback could not attest the existing observation: %v", err)
	}
	check(orderOwner, scope, event, body)

	atomicScope, atomicEvent, atomicTime := create()
	atomic := sign(atomicEvent, atomicTime)
	check(orderOwner, atomicScope, atomicEvent, "")
	if _, err := root.Exec(ctx, `SELECT pg_sleep(GREATEST(0,extract(epoch FROM ($1::timestamptz-clock_timestamp())))+0.01)`, atomicTime); err != nil {
		t.Fatal(err)
	}
	if err := attester.AttestDelivered(ctx, atomic); err != nil {
		t.Fatalf("could not atomically persist signed delivery and witness: %v", err)
	}
	atomicDigest := sha256.Sum256(atomic.Body)
	// A fresh owner connection can authorize the exact source after restart.
	reopenedOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_owner")
	check(reopenedOwner, atomicScope, atomicEvent, hex.EncodeToString(atomicDigest[:]))
	if err := attester.AttestDelivered(ctx, sign(atomicEvent, time.Now())); err != nil {
		t.Fatalf("same body with fresh valid signature did not replay: %v", err)
	}
	var witnesses int
	if err := fulfillmentOwner.QueryRow(ctx, `SELECT count(*) FROM fulfillment.carrier_signed_delivery_attestations WHERE binding_id=$1`,
		atomicEvent.BindingID).Scan(&witnesses); err != nil || witnesses != 1 {
		t.Fatalf("valid callback replay changed the immutable witness count: %d, %v", witnesses, err)
	}
	foreign := atomicScope
	foreign.CustomerID = uuid.NewString()
	check(reopenedOwner, foreign, atomicEvent, "")
	stale, err := NewDeliveryAttester(config, dedicated, func() time.Time { return time.Now().Add(6 * time.Minute) })
	if err != nil || !errors.Is(stale.AttestDelivered(ctx, atomic), ErrUnauthorized) {
		t.Fatal("stale request retained callback authority")
	}
	check(reopenedOwner, atomicScope, atomicEvent, hex.EncodeToString(atomicDigest[:]))
	if _, err := fulfillmentOwner.Exec(ctx, `DELETE FROM fulfillment.carrier_signed_delivery_attestations WHERE binding_id=$1`,
		atomicEvent.BindingID); err == nil {
		t.Fatal("the source owner can delete existing signature evidence")
	}

	// An exception that wins the event lock before Ordering acknowledges the
	// delivery leaves history intact and withdraws the current owner proof.
	// Signed delivery uses the database clock; the historical writer uses the
	// process clock. Make this synthetic later event actually follow both.
	var lastObserved time.Time
	if err := root.QueryRow(ctx, `SELECT max(observed_at) FROM fulfillment.carrier_product_events WHERE binding_id=$1`, atomicEvent.BindingID).Scan(&lastObserved); err != nil {
		t.Fatal(err)
	}
	if wait := time.Until(lastObserved) + time.Millisecond; wait > 0 {
		if wait > 5*time.Second {
			t.Fatal("isolated database and process clocks differ by more than five seconds")
		}
		time.Sleep(wait)
	}
	exceptionTime := time.Now().UTC().Truncate(time.Microsecond)
	exception := Event{BindingID: atomicEvent.BindingID, ConsignmentReference: atomicEvent.ConsignmentReference,
		EventID: "exception-" + uuid.NewString(), Sequence: 3, Stage: StageException, OccurredAt: exceptionTime.Format(time.RFC3339Nano)}
	held, err := reopenedOwner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback(ctx)
	var revision int64
	var heldBody, heldProof, heldConsignment string
	var heldBound, heldOccurred time.Time
	if err := held.QueryRow(ctx, read, readArgs(atomicScope, atomicEvent)...).Scan(&revision, &heldBody, &heldProof,
		&heldConsignment, &heldBound, &heldOccurred); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApplyCallback(ctx, sign(exception, exceptionTime)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("carrier exception bypassed the active Ordering event lock: %v", err)
	}
	if err := held.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if result, err := svc.ApplyCallback(ctx, sign(exception, exceptionTime)); err != nil || result.State != StateException {
		t.Fatalf("real later carrier exception: %v", err)
	}
	check(reopenedOwner, atomicScope, atomicEvent, "")
}
