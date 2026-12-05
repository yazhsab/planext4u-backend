# Durable food placement

Food6 adds `food.place_intents` for newly authorized PostgreSQL orders. Before wallet/payment effects, a short transaction validates the scoped cart and restaurant and saves the complete cart, exact amount and currency, payment method, calculated wallet points, acceptance interval, original cart expiry and caller fingerprint. Runtime privileges prohibit changing these terms. No historical orders/payments are backfilled or financially inferred, and rollback refuses to discard populated authority history.

Fixed bounded command keys identify each wallet debit and payment. Each cart reserves one intent before money, matching the existing unique source-cart order constraint; a different caller key cannot create an unfulfillable second charge. Read-only scoped command lookups recover an effect whose acknowledgement was lost, including after process restart. The recovery worker does not reprice a current cart or reapply a changed wallet denomination. Existing legacy replay receipts remain valid.

Production uses the PostgreSQL payment authority's lookup capability. The small legacy adapter path remains for existing synthetic/test boundaries. `Ready` requires the new table, so migration6 must precede transaction-service rollout.

`RecoverPlaceIntents(ctx, limit)` leases up to100 new active intents, with two-minute leases, bounded45-second attempts and exponential failure backoff. Before initializing a payment, recovery checks the pinned expiry again after payer resolution and bounds initialization by the remaining authorization interval. An expired intent with no payment restores a known debit and closes without creating a payment. An actual payment whose source order was not committed is linked to a new authoritative source: valid captured payments become restaurant-pending; expired payments become `TIMED_OUT` and enqueue the existing compensation workflow. Order creation, its timeline, replay receipt and compensation decision commit together.

The worker stores actual payment references/statuses; missing handoff, unknown provider acknowledgement or refund submission never becomes synthetic capture/settlement. `FOOD_PLACEMENT_PENDING`503 means the same request key remains owned by recovery. `FOOD_PLACEMENT_CANCELLED`409 means authorization ended; refresh the cart before another purchase.

After the payment authority verifies/stores a provider event, the runtime calls `ApplyProviderOutcome(ctx, payment)`. It skips unknown domain references and validates the actual scoped payment, method, amount and order binding. It reconciles pending orders or reopens compensation for a late actual capture/refund on a timed-out/rejected source. It never revives that source. Already applied settled-refund callbacks are no-ops. Existing refund-once authority handles financial deduplication; actual signed settlement, rather than submission, closes refund state.

Validation uses no external provider:

```sh
go test -race ./internal/food
FOOD_PLACE_DATABASE_TEST_URL='postgres://USER@127.0.0.1:PORT/FRESH_DEDICATED_DB?sslmode=disable' \
  go test -tags integration -race ./internal/food \
  -run '^TestPostgresFoodPlacementRecoversLostMoneyAndSourceCommit$' -count=1 -v
```

The real PostgreSQL suite applies the full migration catalogue and injects failed intent persistence, lost wallet/payment acknowledgements, failed source transactions and failed final-intent updates. It covers immutable points after policy changes, no charge after expiry or slow payer resolution, signed capture before source creation, cancellation followed by late signed capture and refund-once/settlement, duplicate settled callbacks, runtime term immutability, cross-customer denial, concurrent retries, exact payment/debit/order counts and wallet-ledger verification. Use a fresh disposable database for each run.
