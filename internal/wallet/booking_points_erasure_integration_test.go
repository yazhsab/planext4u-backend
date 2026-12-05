//go:build integration

package wallet_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresSavedAddressBookingPointsRequiresOriginalUnreversedDebit(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "SAVED_ADDRESS_BOOKING_POINTS_DATABASE_TEST_URL")
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_wallet_runtime")
	bookingOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_booking_owner")
	bookingRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_booking_runtime")
	service, err := wallet.NewPostgresService(runtime, time.Now, wallet.RewardPolicy{}, wallet.Program{})
	if err != nil {
		t.Fatal(err)
	}
	scope := wallet.Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	now := time.Now().UTC().Truncate(time.Microsecond)
	expiry := now.Add(10 * time.Minute)
	booking := uuid.NewString()
	if _, _, err := service.Credit(scope, "saved-address-points-funding", "TEST", "synthetic-points", 500, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	debit, _, err := service.RedeemBefore(ctx, scope, "booking-create-"+booking+"-wallet", booking, 75, expiry)
	if err != nil {
		t.Fatal(err)
	}

	const proof = `SELECT wallet.saved_address_booking_points_debit_closed($1,$2,$3,$4,$5,$6,$7)`
	check := func(tenant, country, subject, source, debitID string, points int64, expires time.Time, want bool) {
		t.Helper()
		var observed bool
		err := bookingOwner.QueryRow(ctx, proof, tenant, country, subject, source, debitID, points, expires).Scan(&observed)
		if err != nil || observed != want {
			t.Fatalf("points proof = %t, %v, want %t", observed, err, want)
		}
	}
	check(scope.TenantID, scope.Country, scope.CustomerID, booking, debit.ID, 75, expiry, true)
	check(scope.TenantID, scope.Country, scope.CustomerID, booking, debit.ID, 76, expiry, false)
	check(scope.TenantID, scope.Country, scope.CustomerID, booking, debit.ID, 75, expiry.Add(time.Second), false)
	check(scope.TenantID, scope.Country, scope.CustomerID, uuid.NewString(), debit.ID, 75, expiry, false)
	check(scope.TenantID, "NG", scope.CustomerID, booking, debit.ID, 75, expiry, false)
	check(uuid.NewString(), scope.Country, scope.CustomerID, booking, debit.ID, 75, expiry, false)
	if _, err = bookingRuntime.Exec(ctx, proof, scope.TenantID, scope.Country, scope.CustomerID, booking, debit.ID, 75, expiry); err == nil {
		t.Fatal("booking runtime received the owner proof grant")
	}
	if _, err = bookingOwner.Exec(ctx, `SELECT 1 FROM wallet.point_purchase_authorizations LIMIT 1`); err == nil {
		t.Fatal("booking owner received raw wallet access")
	}

	lock, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(ctx)
	if _, err = lock.Exec(ctx, `SELECT 1 FROM wallet.accounts WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 FOR UPDATE`, scope.TenantID, scope.Country, scope.CustomerID); err != nil {
		t.Fatal(err)
	}
	check(scope.TenantID, scope.Country, scope.CustomerID, booking, debit.ID, 75, expiry, false)
	if err = lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	check(scope.TenantID, scope.Country, scope.CustomerID, booking, debit.ID, 75, expiry, true)

	if _, _, err = service.RefundDebit(scope, "saved-address-points-refund", debit.ID, booking, 1); err != nil {
		t.Fatal(err)
	}
	check(scope.TenantID, scope.Country, scope.CustomerID, booking, debit.ID, 75, expiry, false)
}
