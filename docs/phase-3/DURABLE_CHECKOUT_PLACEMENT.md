# Durable checkout placement

New PostgreSQL product checkouts persist an authorized placement intent before reserving stock, redeeming points, or creating a payment. The intent binds the authenticated tenant, country and customer, caller idempotency key, quote ID, payment method, complete quoted commercial terms, pricing policy and fixed inventory hold deadline. Runtime privileges permit progress updates but prohibit changing these authorized terms.

The commerce8 migration creates `commerce.checkout_place_intents`. It does not infer new authority from old orders/payments or backfill historical financial activity. Rollback refuses to discard populated intent history. Deploy the migration before the transaction service; checkout readiness checks the table.

Each inventory, wallet, payment and order command has a fixed bounded key derived from the intent ID. Read-only scoped command lookups recover the canonical domain record when a response or progress write was lost. A replay does not reprice the current cart, read a replacement policy, initialize another payment, or reserve with a newly extended deadline. Changed quote/method reuse conflicts.

Checkout creates even COD orders as `PENDING_PAYMENT`. It saves the checkout process and payment link, including immediate payment recovery scheduling, before committing stock and publishing `PLACED`. Consequently a provider callback that arrives before the process link is saved remains recoverable from the intent. A callback after the link has an authoritative checkout target. Stock commit and publication are idempotent; concurrent payment recovery can win publication without creating a second order.

`RecoverPlaceIntents(ctx, limit)` runs alongside payment recovery. Claims use a two-minute lease, attempts have a 45-second context, and failed attempts back off up to 256 seconds. HTTP retries use the same caller key and can claim an idle intent immediately. `CHECKOUT_PLACEMENT_PENDING` means recovery still owns the command: keep its key and retry; do not create a new checkout. `CHECKOUT_PLACEMENT_CANCELLED` means that authorization has ended and compensation has completed.

If authorization expires before a payment record exists, recovery performs only read-only discovery, restores a known wallet debit, and releases its stock hold. It never initializes a provider payment after expiry. A captured payment can fulfill the original still-valid hold after quote expiry. If inventory was released/expired, checkout links a hidden order/process and uses the existing refund-once authority; points are reversed and the order is cancelled. Refund submission does not claim settlement. The intent closes only on the authoritative settled/cancelled outcome, and later signed captures still have a durable process for refund handling.

Validation:

```sh
go test -race ./internal/checkout ./internal/inventory ./internal/payment ./internal/wallet
CHECKOUT_INTENT_DATABASE_TEST_URL='postgres://USER@127.0.0.1:PORT/DEDICATED_DB?sslmode=disable' \
  go test -tags integration -race ./internal/checkout \
  -run '^TestPostgresPlaceIntentRecovers' -count=1 -v
```

Use a dedicated disposable database. The integration suite applies the full migration catalogue and injects failures around real stock reservations, wallet debits, provider payment records, staged orders, process links, stock commit, publication and receipt writes. It exercises an actual signed fixture capture before order creation, immutable terms after policy/cart changes, expiry without provider calls, refund submission and signed settlement, scope isolation, concurrent retries and exact-once row/stock/wallet assertions. It makes no external provider calls.
