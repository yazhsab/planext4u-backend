package booking

import (
	"context"
	"errors"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestServiceAddressIsOwnedZoneMatchedImmutableAndDisclosedOnlyDuringActiveService(t *testing.T) {
	service, wallets, _, _ := bookingFixture(t)
	hold, _, err := service.Hold(testScope(), "address-authority-hold-001", "slot-cleaning-001", "600001")
	if err != nil {
		t.Fatal(err)
	}
	walletScope := wallet.Scope{TenantID: testScope().TenantID, Country: "IN", CustomerID: testScope().CustomerID}
	before, _ := wallets.Account(walletScope)
	request := CreateBookingRequest{HoldID: hold.ID, PaymentMethod: payment.MethodWallet}
	for _, addressID := range []string{"", "address-someone-else-001"} {
		request.AddressID = addressID
		if _, _, err := service.Create(context.Background(), testScope(), "address-authority-create-001", request); !errors.Is(err, ErrAddressRequired) {
			t.Fatalf("invalid destination accepted: %v", err)
		}
	}
	addressKey := scopeKey(testScope()) + ":address-service-001"
	address := service.addresses[addressKey]
	address.PostalCode = "600002"
	service.addresses[addressKey] = address
	request.AddressID = address.AddressID
	if _, _, err := service.Create(context.Background(), testScope(), "address-authority-create-001", request); !errors.Is(err, ErrAddressRequired) {
		t.Fatalf("saved address changed hold locality: %v", err)
	}
	after, _ := wallets.Account(walletScope)
	if after.Balance != before.Balance {
		t.Fatal("invalid address caused a financial effect")
	}
	address.PostalCode = "600001"
	service.addresses[addressKey] = address
	value, _, err := service.Create(context.Background(), testScope(), "address-authority-create-001", request)
	if err != nil || value.ServiceAddress == nil {
		t.Fatalf("valid address: %+v %v", value, err)
	}
	address.Line1 = "New address after booking"
	service.addresses[addressKey] = address
	provider := testProviderActor()
	requested, err := service.Get(provider, value.ID)
	if err != nil || requested.ServiceAddress != nil {
		t.Fatalf("requested service disclosed destination: %+v %v", requested, err)
	}
	accepted, _, err := service.ProviderTransition(provider, "address-authority-accept-001", value.ID, value.Revision, StatusAccepted, "")
	if err != nil || accepted.ServiceAddress == nil || accepted.ServiceAddress.Line1 != "42 Service Lane" {
		t.Fatalf("immutable accepted destination: %+v %v", accepted, err)
	}
	if _, _, err := service.Cancel(testScope(), "address-authority-cancel-001", value.ID, accepted.Revision, "Customer schedule changed"); err != nil {
		t.Fatal(err)
	}
	replayed, replay, err := service.ProviderTransition(provider, "address-authority-accept-001", value.ID, value.Revision, StatusAccepted, "")
	if err != nil || !replay || replayed.ServiceAddress != nil {
		t.Fatalf("terminal accepted replay disclosed destination: %+v %v", replayed, err)
	}
}

func TestLegacyBookingWithoutDestinationCannotStartTravel(t *testing.T) {
	service, _, _, _ := bookingFixture(t)
	hold, _, _ := service.Hold(testScope(), "legacy-address-hold-0001", "slot-cleaning-001", "600001")
	value, _, err := service.Create(context.Background(), testScope(), "legacy-address-create-001", CreateBookingRequest{HoldID: hold.ID, AddressID: "address-service-001", PaymentMethod: payment.MethodWallet})
	if err != nil {
		t.Fatal(err)
	}
	value.ServiceAddress = nil
	service.bookings[value.ID] = value
	accepted, _, err := service.ProviderTransition(testProviderActor(), "legacy-address-accept-01", value.ID, value.Revision, StatusAccepted, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.ProviderTransition(testProviderActor(), "legacy-address-enroute01", value.ID, accepted.Revision, StatusProviderEnRoute, ""); !errors.Is(err, ErrAddressRequired) {
		t.Fatalf("legacy destination fabricated or travel permitted: %v", err)
	}
}
