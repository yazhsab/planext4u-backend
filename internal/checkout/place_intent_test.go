package checkout

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

// This store models durable acceptance and acknowledgement loss. Domain records
// are retained independently, just as they are in the PostgreSQL integration.
type testPlaceIntentStore struct {
	stateStore
	mu     sync.Mutex
	quote  Quote
	intent placeIntent
	result *PlaceResult
	linked bool
	fail   string
	failed bool
	clock  func() time.Time
}

func (s *testPlaceIntentStore) Quote(scope Scope, id string) (Quote, bool, error) {
	return s.quote, s.quote.scope == scope && s.quote.ID == id, nil
}
func (s *testPlaceIntentStore) Address(scope Scope, id string) (Address, bool, error) {
	return s.quote.Address, s.quote.scope == scope && s.quote.Address.ID == id, nil
}
func (s *testPlaceIntentStore) LoadPlace(scope Scope, key, fp string) (PlaceResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.result == nil {
		return PlaceResult{}, false, nil
	}
	if s.intent.Scope != scope {
		return PlaceResult{}, false, nil
	}
	if s.intent.Key != key {
		return PlaceResult{}, false, nil
	}
	if s.intent.Fingerprint != fp {
		return PlaceResult{}, false, ErrIdempotencyConflict
	}
	return clonePlaceResult(*s.result), true, nil
}
func (s *testPlaceIntentStore) SavePlace(scope Scope, key, fp string, v PlaceResult, p process) (PlaceResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.linked {
		return PlaceResult{}, false, errors.New("publication was not linked")
	}
	if s.fail == "receipt" && !s.failed {
		s.failed = true
		return PlaceResult{}, false, errors.New("lost receipt write")
	}
	s.result = &v
	return v, false, nil
}
func (s *testPlaceIntentStore) loadPlaceIntent(_ context.Context, scope Scope, key, fp string) (placeIntent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.intent
	if v.ID == "" || v.Scope != scope || v.Key != key {
		return placeIntent{}, false, nil
	}
	if v.Fingerprint != fp {
		return placeIntent{}, false, ErrIdempotencyConflict
	}
	return v, true, nil
}
func (s *testPlaceIntentStore) createPlaceIntent(_ context.Context, v placeIntent) (placeIntent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.intent.ID != "" {
		return s.intent, true, nil
	}
	v.State = "ACTIVE"
	s.intent = v
	return v, false, nil
}
func (s *testPlaceIntentStore) claimPlaceIntent(_ context.Context, id string) (placeIntent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.intent
	if v.ID != id || v.State != "ACTIVE" || v.Token != "" {
		return placeIntent{}, false, nil
	}
	v.Token = "test-lease"
	v.Attempts++
	s.intent = v
	return v, true, nil
}
func (s *testPlaceIntentStore) claimNextPlaceIntent(ctx context.Context) (placeIntent, bool, error) {
	return s.claimPlaceIntent(ctx, s.intent.ID)
}
func (s *testPlaceIntentStore) savePlaceProgress(_ context.Context, v placeIntent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stage := ""
	switch {
	case v.Progress.OrderID != "":
		stage = "order"
	case v.Progress.PaymentID != "":
		stage = "payment"
	case v.Progress.WalletDebitID != "":
		stage = "wallet"
	case v.Progress.ReservationID != "":
		stage = "stock"
	}
	if s.fail == stage && !s.failed {
		s.failed = true
		return errors.New("lost " + stage + " acknowledgement")
	}
	s.intent.Progress = v.Progress
	return nil
}
func (s *testPlaceIntentStore) finishPlaceIntent(_ context.Context, v placeIntent, state string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.intent.State = state
	s.intent.Token = ""
	return nil
}
func (s *testPlaceIntentStore) linkPlaceProcess(_ context.Context, v placeIntent, p process) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail == "link" && !s.failed {
		s.failed = true
		return errors.New("link unavailable")
	}
	s.linked = true
	return nil
}

func TestPlacementIntentSurvivesEachLostAcknowledgementAndPinsAuthorizedTerms(t *testing.T) {
	for _, stage := range []string{"stock", "wallet", "payment", "order", "link", "receipt"} {
		t.Run(stage, func(t *testing.T) {
			fixture := newCheckoutFixture(t, WalletHybrid)
			q, _, err := fixture.service.Quote(context.Background(), fixture.scope, "intent-unit-quote-0001", QuoteRequest{CartRevision: 1, AddressID: "address-home-001", DeliverySlot: "slot-standard-001", WalletPoints: 400})
			if err != nil {
				t.Fatal(err)
			}
			store := &testPlaceIntentStore{quote: q, fail: stage}
			fixture.service.store = store
			key := strings.Repeat("k", 128)
			_, _, err = fixture.service.Place(context.Background(), fixture.scope, key, q.ID, payment.MethodCOD)
			if !errors.Is(err, ErrPlacementPending) || store.intent.ID == "" || !store.failed {
				t.Fatalf("stage %s: %v intent=%+v", stage, err, store.intent)
			}
			// A catalog change after durable authorization must not reprice this
			// already accepted command, even if its caller retries after a restart.
			fixture.provider.setPrice(90000)
			fixture.service.config.Policies[0].WalletPointValueMinor = 1000
			fixture.service.config.Policies[0].ProductTaxTreatment = ProductTaxInclusive
			result, replayed, err := fixture.service.Place(context.Background(), fixture.scope, key, q.ID, payment.MethodCOD)
			if err != nil || !replayed || result.Order.Status != order.StatusPlaced || result.Reservation.State != inventory.StateCommitted || result.Order.Snapshot.Total.AmountMinor != q.Total.AmountMinor {
				t.Fatalf("resume: %+v replay=%v err=%v", result, replayed, err)
			}
			available, _ := fixture.inventory.Available(inventory.Scope{TenantID: fixture.scope.TenantID, Country: "IN"}, "variant-local-001")
			if available != 8 {
				t.Fatalf("duplicate reserve: %d", available)
			}
			account, _ := fixture.wallet.Account(walletScope(fixture.scope))
			if account.Balance != 600 {
				t.Fatalf("duplicate debit: %d", account.Balance)
			}
			if _, _, err = fixture.service.Place(context.Background(), fixture.scope, key, q.ID, payment.MethodRazorpay); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("changed method reused accepted intent: %v", err)
			}
		})
	}
}

func TestExpiredUnchargedIntentRestoresDebitWithoutStartingPayment(t *testing.T) {
	now := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	fixture := newCheckoutFixtureWithClock(t, WalletHybrid, func() time.Time { return now })
	q, _, err := fixture.service.Quote(context.Background(), fixture.scope, "intent-expire-quote-0001", QuoteRequest{CartRevision: 1, AddressID: "address-home-001", DeliverySlot: "slot-standard-001", WalletPoints: 400})
	if err != nil {
		t.Fatal(err)
	}
	store := &testPlaceIntentStore{quote: q, fail: "wallet"}
	fixture.service.store = store
	key := "intent-expire-place-0001"
	if _, _, err = fixture.service.Place(context.Background(), fixture.scope, key, q.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementPending) {
		t.Fatal(err)
	}
	now = now.Add(20 * time.Minute)
	if count, err := fixture.service.RecoverPlaceIntents(context.Background(), 10); count != 1 || err != nil {
		t.Fatalf("expire recovery %d %v", count, err)
	}
	_, found, err := fixture.payment.FindPaymentByCommand(context.Background(), payment.Scope{TenantID: fixture.scope.TenantID, Country: "IN", CustomerID: fixture.scope.CustomerID}, placeStep(store.intent, "payment"))
	if err != nil || found {
		t.Fatalf("expired authority initialized a payment: %v %v", found, err)
	}
	account, _ := fixture.wallet.Account(walletScope(fixture.scope))
	if account.Balance != 1000 {
		t.Fatalf("debit not restored: %d", account.Balance)
	}
	available, _ := fixture.inventory.Available(inventory.Scope{TenantID: fixture.scope.TenantID, Country: "IN"}, "variant-local-001")
	if available != 10 {
		t.Fatalf("hold not restored: %d", available)
	}
	if _, _, err = fixture.service.Place(context.Background(), fixture.scope, key, q.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementCancelled) {
		t.Fatalf("cancelled intent restarted: %v", err)
	}
}

func TestPlacementIntentStoreFailurePrecedesAllSideEffects(t *testing.T) {
	fixture := newCheckoutFixture(t, WalletHybrid)
	q, _, _ := fixture.service.Quote(context.Background(), fixture.scope, "intent-before-quote-0001", QuoteRequest{CartRevision: 1, AddressID: "address-home-001", DeliverySlot: "slot-standard-001", WalletPoints: 400})
	base := &testPlaceIntentStore{quote: q}
	fixture.service.store = &rejectIntentStore{testPlaceIntentStore: base}
	_, _, err := fixture.service.Place(context.Background(), fixture.scope, "intent-before-place-0001", q.ID, payment.MethodCOD)
	if err == nil {
		t.Fatal("intent persistence failure was ignored")
	}
	stock, _ := fixture.inventory.Available(inventory.Scope{TenantID: fixture.scope.TenantID, Country: "IN"}, "variant-local-001")
	account, _ := fixture.wallet.Account(walletScope(fixture.scope))
	if stock != 10 || account.Balance != 1000 {
		t.Fatalf("effect before durable intent: stock=%d balance=%d", stock, account.Balance)
	}
}

type rejectIntentStore struct{ *testPlaceIntentStore }

func walletScope(scope Scope) wallet.Scope {
	return wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
}

func (*rejectIntentStore) createPlaceIntent(context.Context, placeIntent) (placeIntent, bool, error) {
	return placeIntent{}, false, errors.New("storage unavailable")
}
