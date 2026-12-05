//go:build integration

package checkout

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/commerce"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/releaseworkload"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type releaseQuoteCatalog struct{ snapshot commerce.VariantSnapshot }

func (catalog releaseQuoteCatalog) Resolve(_ context.Context, _ commerce.Scope, variantID string) (commerce.VariantSnapshot, error) {
	if variantID != catalog.snapshot.VariantID {
		return commerce.VariantSnapshot{}, commerce.ErrVariantNotFound
	}
	return catalog.snapshot, nil
}

func TestPostgresReleaseCheckoutQuoteEdgeWorkload(t *testing.T) {
	profile, sustained := releaseworkload.Sustained(t)
	const budget = 350 * time.Millisecond
	planned := 96
	if sustained {
		var duration time.Duration
		planned, duration = profile.Plan()
		if duration > 8*time.Minute {
			t.Fatal("checkout edge profile exceeds the fixture quote lifetime")
		}
	}
	ctx, root := releaseworkload.Database(t)
	fixture := newPGPlaceFixture(t, root)
	scope, other := fixture.scope, uuid.NewString()
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_runtime")
	walletPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_wallet_runtime")
	store, err := NewPostgresStore(runtime, fixture.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	points, err := wallet.NewPostgresService(walletPool, fixture.clock, wallet.RewardPolicy{}, wallet.Program{})
	if err != nil {
		t.Fatal(err)
	}
	line := fixture.quote.Items[0]
	cart, err := commerce.NewPostgresService(runtime, releaseQuoteCatalog{snapshot: commerce.VariantSnapshot{
		VariantID: line.VariantID, ItemID: line.ItemID, VendorID: line.VendorID, ItemName: line.ItemName, VariantName: line.VariantName,
		UnitPrice: line.UnitPrice, Available: true, Stock: 10, MaxPerOrder: 5,
	}}, fixture.clock)
	if err != nil {
		t.Fatal(err)
	}
	var customerCart commerce.Cart
	for _, customer := range []string{scope.CustomerID, other} {
		changed, _, err := cart.Change(ctx, commerce.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: customer},
			"edge-cart-fixture-01", 0, line.VariantID, line.Quantity)
		if err != nil || changed.Revision != 1 {
			t.Fatalf("could not seed scoped cart at revision 1: %v", err)
		}
		if customer == scope.CustomerID {
			customerCart = changed
		}
	}
	fixture.service.store, fixture.service.deps.Cart, fixture.service.deps.Wallet = store, cart, points

	handler, err := NewHandler(fixture.service)
	if err != nil {
		t.Fatal(err)
	}
	edge := releaseworkload.NewEdge(t, ctx, root, handler, "/v1/checkout", scope.TenantID, scope.CustomerID, other, planned)
	terms := QuoteRequest{CartRevision: customerCart.Revision, AddressID: fixture.quote.Address.ID,
		DeliverySlot: fixture.quote.Delivery.ID, WalletPoints: 400}
	body, err := json.Marshal(terms)
	if err != nil {
		t.Fatal(err)
	}
	request := func(key string) releaseworkload.EdgeRequest {
		return releaseworkload.EdgeRequest{Method: http.MethodPost, Path: "/v1/checkout/quotes", Key: key, Body: body}
	}
	readQuote := func(ctx context.Context, input releaseworkload.EdgeRequest) (PublicQuote, bool, error) {
		response, err := edge.Request(ctx, input)
		if err != nil || response.Status != http.StatusCreated {
			return PublicQuote{}, false, fmt.Errorf("checkout quote HTTP %d %s (%v)", response.Status, response.ProblemCode(), err)
		}
		var quote PublicQuote
		if err := json.Unmarshal(response.Body, &quote); err != nil {
			return PublicQuote{}, false, err
		}
		return quote, response.Header.Get("X-Idempotent-Replay") == "true", nil
	}
	original := request("release-edge-quote-primary")
	golden, replay, err := readQuote(ctx, original)
	if err != nil || replay || golden.ID == "" || golden.CartRevision != 1 || golden.Address.ID != terms.AddressID || golden.Delivery.ID != terms.DeliverySlot ||
		golden.Subtotal != (Money{AmountMinor: 20000, Currency: "INR"}) ||
		golden.Total != (Money{AmountMinor: 19600, Currency: "INR"}) ||
		golden.WalletApplied != (Money{AmountMinor: 400, Currency: "INR"}) || golden.WalletPointsRedeemed != 400 ||
		golden.MarketplaceCommission != (Money{AmountMinor: 2000, Currency: "INR"}) ||
		!golden.ExpiresAt.Equal(golden.CreatedAt.Add(10*time.Minute)) {
		t.Fatalf("initial quote did not match the exact scoped pricing fixture: %v", err)
	}
	sameTerms := func(quote PublicQuote) bool {
		quote.ID = golden.ID
		return reflect.DeepEqual(quote, golden)
	}
	changed := original
	changedTerms := terms
	changedTerms.WalletPoints = 399
	changed.Body, _ = json.Marshal(changedTerms)
	conflict, err := edge.Request(ctx, changed)
	if err != nil || conflict.Status != http.StatusConflict || conflict.ProblemCode() != "IDEMPOTENCY_KEY_REUSED" {
		t.Fatalf("a changed quote request reused the prior command: HTTP %d %s (%v)", conflict.Status, conflict.ProblemCode(), err)
	}

	const concurrency = 8
	type attempt struct {
		quote  PublicQuote
		replay bool
		err    error
	}
	duplicates := make(chan attempt, concurrency)
	var group sync.WaitGroup
	shared := request("release-edge-quote-shared")
	for range concurrency {
		group.Go(func() {
			quote, replay, err := readQuote(ctx, shared)
			duplicates <- attempt{quote, replay, err}
		})
	}
	group.Wait()
	close(duplicates)
	sharedID, newResults := "", 0
	for result := range duplicates {
		if result.err != nil || result.quote.ID == "" || !sameTerms(result.quote) {
			t.Fatal("concurrent quote receipt changed:", result.err)
		}
		if sharedID == "" {
			sharedID = result.quote.ID
		}
		if result.quote.ID != sharedID {
			t.Fatal("concurrent quote retries produced multiple IDs")
		}
		if !result.replay {
			newResults++
		}
	}
	if newResults != 1 {
		t.Fatalf("concurrent quote write produced %d new receipts", newResults)
	}

	fault := request("release-edge-quote-fault")
	assertQuoteRows := func(ctx context.Context, want, wantFault int) {
		t.Helper()
		var quotes, commands, faultCommands int
		err := root.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM commerce.checkout_quotes WHERE tenant_id=$1),
			       count(*), count(*) FILTER (WHERE idempotency_key=$2)
			FROM commerce.checkout_commands WHERE tenant_id=$1 AND command_type='QUOTE'`, scope.TenantID, fault.Key).
			Scan(&quotes, &commands, &faultCommands)
		if err != nil || quotes != want || commands != want || faultCommands != wantFault {
			t.Fatalf("quote state diverged: quotes=%d commands=%d fault_commands=%d wanted=%d (%v)", quotes, commands, faultCommands, want, err)
		}
	}
	edge.CheckAuthority(t, ctx, root, releaseworkload.EdgeAuthorityScenario{
		Request: original, FaultRequest: fault, PrimaryStatus: http.StatusCreated, OtherStatus: http.StatusNotFound, OtherCode: "RESOURCE_NOT_FOUND",
		Recover: func() {
			// Fixture, original, and shared quotes are the only existing receipts.
			assertQuoteRows(ctx, 3, 0)
			recovered, replay, err := readQuote(ctx, fault)
			if err != nil || replay || recovered.ID == "" || !sameTerms(recovered) {
				t.Fatal("the same fresh quote did not commit after Identity recovery:", err)
			}
			again, replay, err := readQuote(ctx, fault)
			if err != nil || !replay || !reflect.DeepEqual(again, recovered) {
				t.Fatal("the recovered quote did not replay exactly:", err)
			}
			assertQuoteRows(ctx, 4, 1)
		},
	})
	keys := make([]string, planned)
	quoteIDs := make([]string, planned)
	for i := range keys {
		keys[i] = fmt.Sprintf("release-edge-quote-%06d", i)
	}
	operation := func(ctx context.Context, i int) error {
		quote, replay, err := readQuote(ctx, request(keys[i]))
		if err != nil {
			return err
		}
		if replay || quote.ID == "" || !sameTerms(quote) {
			return fmt.Errorf("fresh quote returned changed terms or a replay")
		}
		quoteIDs[i] = quote.ID
		return nil
	}
	if sustained {
		releaseworkload.RunSustained(t, t.Context(), "checkout_edge_quote_http", profile, budget, operation)
	} else {
		releaseworkload.Run(t, ctx, "checkout_edge_quote_http", planned, 8, budget, operation)
	}
	proof, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	assertQuoteRows(proof, planned+4, 1)
	var matched int
	err = root.QueryRow(proof, `
		SELECT count(*) FROM commerce.checkout_commands c
		JOIN commerce.checkout_quotes q ON q.id::text=c.response_payload->>'id'
			AND q.tenant_id=c.tenant_id AND q.country=c.country AND q.customer_identity_id=c.customer_identity_id
		JOIN unnest($4::text[], $5::text[]) AS expected(command_key,quote_id)
			ON expected.command_key=c.idempotency_key AND expected.quote_id=q.id::text
		WHERE c.tenant_id=$1 AND c.country=$2 AND c.customer_identity_id=$3 AND c.command_type='QUOTE'
		  AND q.cart_id=$6 AND q.cart_revision=1 AND q.snapshot=c.response_payload AND q.request_fingerprint=c.request_fingerprint`,
		scope.TenantID, scope.Country, scope.CustomerID, keys, quoteIDs, customerCart.ID).Scan(&matched)
	if err != nil || matched != planned {
		t.Fatalf("persisted quote/replay pairs=%d want=%d (%v)", matched, planned, err)
	}
	fixture.assertExactlyOnce(t, proof, 0, 0, 0, 0, 1000, 10)
	if fixture.provider.initializations.Load() != 0 || fixture.provider.refunds.Load() != 0 {
		t.Fatal("quote workload invoked payment provider")
	}
	edge.CheckMeasuredRequests(t, planned, map[string]any{
		"persisted_quote_and_replay_pairs": matched, "concurrent_retry_attempts": concurrency,
		"concurrent_retry_new_receipts": newResults, "changed_key_payload_denied": true, "foreign_customer_address_denied": true,
		"identity_recovery_created_same_key_once": true, "payment_provider_calls": 0, "purchase_side_effects": 0,
	})
}
