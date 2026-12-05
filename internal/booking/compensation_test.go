package booking

import (
	"context"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type retryRefundPayments struct {
	PaymentService
	fail bool
}

func (payments *retryRefundPayments) RequestRefundOnce(ctx context.Context, scope payment.Scope, id string, amount payment.Money, reason string) (payment.Payment, error) {
	if payments.fail {
		return payment.Payment{}, payment.ErrProviderUnavailable
	}
	return payments.PaymentService.(interface {
		RequestRefundOnce(context.Context, payment.Scope, string, payment.Money, string) (payment.Payment, error)
	}).RequestRefundOnce(ctx, scope, id, amount, reason)
}

func TestProviderDeclineCompensatesWalletAndSafelyRetriesProviderFailure(t *testing.T) {
	service, wallets, _, payments := bookingFixture(t)
	hold, _, err := service.Hold(testScope(), "decline-hold-recovery-001", "slot-cleaning-001", "600001")
	if err != nil {
		t.Fatal(err)
	}
	value, _, err := service.Create(context.Background(), testScope(), "decline-create-recovery-1", CreateBookingRequest{AddressID: "address-service-001", HoldID: hold.ID, PaymentMethod: payment.MethodWallet})
	if err != nil {
		t.Fatal(err)
	}
	bridge := &retryRefundPayments{PaymentService: payments, fail: true}
	service.payments = bridge
	requested, _, err := service.ProviderTransition(testProviderActor(), "decline-recovery-command1", value.ID, value.Revision, StatusDeclined, "Provider is unavailable")
	if err != nil || requested.Status != StatusDeclineRequested {
		t.Fatalf("provider decision was not persisted=%+v %v", requested, err)
	}
	current, err := service.Get(testProviderActor(), value.ID)
	if err != nil || current.Status != StatusDeclineRequested || current.Revision != value.Revision+1 {
		t.Fatalf("failed compensation released booking: %+v %v", current, err)
	}
	pendingSlots, err := service.Slots(testScope(), value.Offering.ID, value.Slot.StartsAt, value.Slot.EndsAt)
	if err != nil || len(pendingSlots) != 1 || pendingSlots[0].Remaining != 1 {
		t.Fatalf("pending refund retained declined appointment capacity: %+v %v", pendingSlots, err)
	}
	bridge.fail = false
	if count, err := service.RecoverProviderDeclines(context.Background(), 100); err != nil || count != 1 {
		t.Fatalf("recovery=%d %v", count, err)
	}
	declined, err := service.Get(testProviderActor(), value.ID)
	if err != nil || declined.Status != StatusDeclined || declined.Payment.Status != payment.StatusRefundSubmitted {
		t.Fatalf("decline=%+v err=%v", declined, err)
	}
	account, err := wallets.Account(wallet.Scope{TenantID: testScope().TenantID, Country: testScope().Country, CustomerID: testScope().CustomerID})
	if err != nil || account.Balance != 100000 {
		t.Fatalf("wallet double credit or missing refund: %+v %v", account, err)
	}
	if _, replay, err := service.ProviderTransition(testProviderActor(), "decline-recovery-command1", value.ID, value.Revision, StatusDeclined, "Provider is unavailable"); err != nil || !replay {
		t.Fatalf("decline replay: %v %v", replay, err)
	}
	slots, err := service.Slots(testScope(), value.Offering.ID, value.Slot.StartsAt, value.Slot.EndsAt)
	if err != nil || len(slots) != 1 || slots[0].Remaining != 1 {
		t.Fatalf("declined slot retained capacity: %+v %v", slots, err)
	}
}
