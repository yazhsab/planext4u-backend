//go:build integration

package fulfillment_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

type productProofDispatch struct{}

func (productProofDispatch) ValidateDispatch(context.Context, fulfillment.Actor, fulfillment.TaskSeed) error {
	return nil
}

func TestPostgresSavedAddressProductShipmentProofUsesExactAcknowledgedLifecycle(t *testing.T) {
	const dsnVar = "SAVED_ADDRESS_PRODUCT_DELIVERY_DATABASE_TEST_URL"
	if dsn := os.Getenv(dsnVar); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("product delivery proof requires a disposable local authority database")
		}
	}
	ctx, root := integrationfixture.Database(t, dsnVar)
	commerceOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_owner")
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	tenant, rider, taskID, orderID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	shopper, vendor, photo, shipment := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond).Add(789 * time.Nanosecond)
	if _, err := root.Exec(ctx, `INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,
		chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
		VALUES($1,'IN','synthetic-product-proof',60,60,60,0,0,0,$2)`, tenant, now); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Exec(ctx, `INSERT INTO fulfillment.rider_profiles
		(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,
		 bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
		VALUES($1,$2,'IN',$3,1,'APPROVED','Synthetic rider','****0001','BIKE','SYNTHETIC',
		 'synthetic-bank','VERIFIED',ARRAY['600001'],2,'[]',$4,$4)`, uuid.NewString(), tenant, rider, now); err != nil {
		t.Fatal(err)
	}
	service, err := fulfillment.NewPostgresService(runtime, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	service.SetDispatchAuthority(productProofDispatch{})
	service.SetMediaValidator(signatureProofPhotoAuthority{tenant, rider, taskID, photo})
	riderActor := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: rider, Roles: []string{"RIDER"}}
	dispatch := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}, MFAVerified: true}
	if _, _, err := service.StartDuty(riderActor, "synthetic-product-proof-duty", "600001"); err != nil {
		t.Fatal(err)
	}
	seed := fulfillment.TaskSeed{ID: taskID, OrderID: orderID, ShipmentID: shipment, OrderType: "PRODUCT",
		RegionID: "CHENNAI", TerritoryID: uuid.NewString(), ZoneID: "600001", DistanceMeters: 500,
		Pickup:  fulfillment.Stop{Label: "Synthetic pickup", AddressToken: "pickup_token", Point: fulfillment.Point{Latitude: 13.0827, Longitude: 80.2707}},
		Dropoff: fulfillment.Stop{Label: "Synthetic dropoff", AddressToken: "dropoff_token", Point: fulfillment.Point{Latitude: 13.083, Longitude: 80.271}},
		Earning: fulfillment.Money{AmountMinor: 3000, Currency: "INR"}, DeliveryOTP: "123456", CustomerID: shopper, CounterpartyID: vendor}
	value, err := service.SeedTask(dispatch, seed)
	if err != nil {
		t.Fatal(err)
	}
	const proof = `SELECT fulfillment.saved_address_delivered_product_fingerprint($1,$2,$3,$4,$5,$6,$7,$8,$9)`
	var cutoff time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&cutoff); err != nil {
		t.Fatal(err)
	}
	args := []any{tenant, "IN", shopper, vendor, orderID, shipment, photo, uuid.NewString(), cutoff}
	read := func(row pgx.Row) string {
		t.Helper()
		var fingerprint *string
		if err := row.Scan(&fingerprint); err != nil {
			t.Fatal(err)
		}
		if fingerprint == nil {
			return ""
		}
		return *fingerprint
	}
	check := func(want string, args ...any) {
		t.Helper()
		if got := read(commerceOwner.QueryRow(ctx, proof, args...)); got != want {
			t.Fatalf("owner proof present=%t, expected=%t or stable digest mismatch", got != "", want != "")
		}
	}
	check("", args...)
	value, _, err = service.OfferTask(dispatch, "synthetic-product-proof-offer", value.ID, value.Revision)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	value, _, err = service.AcceptOffer(riderActor, "synthetic-product-proof-accept", value.ID, value.Revision)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	value, _, err = service.MarkPickedUp(riderActor, "synthetic-product-proof-pickup", value.ID, value.Revision)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	integrationfixture.ReadyDeliveryPhoto(t, ctx, root, tenant, "IN", rider, value.ID, photo, now)
	completion := fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: photo}
	delivered, _, err := service.CompleteDelivery(riderActor, "synthetic-product-proof-completion", value.ID, value.Revision, completion)
	if err != nil {
		t.Fatal(err)
	}
	var eventID string
	if err := root.QueryRow(ctx, `SELECT id FROM fulfillment.delivery_sync_outbox WHERE task_id=$1 AND task_revision=$2`, taskID, delivered.Revision).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	args[7] = eventID
	check("", args...)
	now = now.Add(time.Second)
	var acknowledged []string
	sink := signatureProofEventSink(func(_ context.Context, event fulfillment.DeliveryEvent) error {
		if event.TenantID != tenant || event.Country != "IN" || event.TaskID != taskID || event.OrderID != orderID || event.ShipmentID != shipment ||
			event.CustomerID != shopper || event.CounterpartyID != vendor || event.RiderID != rider || event.CashCollected {
			return errors.New("unexpected product shipment event scope")
		}
		acknowledged = append(acknowledged, event.Status)
		return nil
	})
	if count, err := service.ProcessDeliveryEvents(ctx, sink, 10); err != nil || count != 3 ||
		strings.Join(acknowledged, ",") != "ASSIGNED,PICKED_UP,DELIVERED" {
		t.Fatalf("actual shipment acknowledgment: count=%d statuses=%v err=%v", count, acknowledged, err)
	}
	digest := read(commerceOwner.QueryRow(ctx, proof, args...))
	if len(digest) != sha256.Size*2 {
		t.Fatal("exact acknowledged product proof missing")
	}
	if _, replay, err := service.CompleteDelivery(riderActor, "synthetic-product-proof-completion", value.ID, value.Revision, completion); err != nil || !replay {
		t.Fatalf("retained original completion failed replay: %v", err)
	}
	check(digest, args...)
	for index, foreign := range map[int]any{0: uuid.NewString(), 1: "NG", 2: uuid.NewString(), 3: uuid.NewString(),
		4: uuid.NewString(), 5: uuid.NewString(), 6: uuid.NewString(), 7: uuid.NewString(), 8: now.Add(-time.Second)} {
		input := append([]any{}, args...)
		input[index] = foreign
		check("", input...)
	}
	if _, err := runtime.Exec(ctx, proof, args...); err == nil {
		t.Fatal("fulfillment runtime gained owner proof access")
	}
	if _, err := commerceOwner.Exec(ctx, `SELECT * FROM fulfillment.delivery_sync_outbox`); err == nil {
		t.Fatal("Commerce owner gained raw delivery history access")
	}
	for _, mutation := range []string{
		`UPDATE fulfillment.delivery_sync_outbox SET completed_at=NULL WHERE task_id=$1 AND task_revision=$2`,
		`UPDATE fulfillment.delivery_sync_outbox SET payload=jsonb_set(payload,'{customer_id}','"malformed"') WHERE task_id=$1 AND task_revision=$2`,
		`UPDATE fulfillment.delivery_sync_outbox SET payload=jsonb_set(payload,'{occurred_at}','"infinity"') WHERE task_id=$1 AND task_revision=$2`,
		`DELETE FROM fulfillment.delivery_sync_outbox WHERE task_id=$1 AND task_revision=$2`,
	} {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, mutation, taskID, delivered.Revision); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		if read(tx.QueryRow(ctx, proof, args...)) != "" {
			tx.Rollback(ctx)
			t.Fatal("malformed, pending or missing acknowledgment supplied proof")
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := commerceOwner.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if read(tx.QueryRow(ctx, proof, args...)) != digest {
		t.Fatal("read-only owner proof unavailable")
	}
	var blocked *pgconn.PgError
	if _, err := runtime.Exec(ctx, `UPDATE fulfillment.delivery_sync_outbox SET completed_at=completed_at WHERE task_id=$1 AND task_revision=$2`, taskID, delivered.Revision); !errors.As(err, &blocked) || blocked.Code != "40001" {
		t.Fatalf("concurrent outbox writer escaped exact task fence: %v", err)
	}
}
