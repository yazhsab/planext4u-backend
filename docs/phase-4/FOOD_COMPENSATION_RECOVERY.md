# Food rejection and timeout compensation

Updated: 2026-11-04. Applies to the durable transaction runtime.

Online orders first persist PENDING_PAYMENT, with a bounded payment window and
the payment authority's public checkout handoff. This state is absent from the
vendor queue, and direct restaurant transitions also reject uncaptured payments.
The customer can resume the existing checkout after restart. Only the owning
customer receives its public handoff; vendor views never receive it. Opening or
returning from checkout cannot release an order to the kitchen.

`ReconcilePayments(ctx, limit)` and customer order reads observe the scoped
payment authority. After a successful capture is observed, the canonical order
enters PENDING_RESTAURANT with a fresh acceptance window. A payment window that
expires first records a TIMED_OUT decision and durable compensation intent.
Checking oldest pending payments rotates fairly instead of allowing the first
100 unpaid rows to starve subsequent orders. No historical orders are promoted
or charged in bulk by the migration.

Food and service booking initialize online providers using the authenticated
customer's scoped identity resolver and CreateWithPayer capability. Missing
resolver/provider support fails closed. Paystack requires an owned valid email;
no placeholder payer is invented. Real provider credentials and native checkout
acceptance remain deployment checks. The customer Food checkout supports Wallet
and the currency's online provider; it no longer offers unsupported Cash. An
ambiguous app retry reuses its command key, and payment return always checks the
server rather than fabricating CAPTURED.

Restaurant rejection and acceptance timeout commit the canonical REJECTED or
TIMED_OUT status, replay receipt and a food-owned compensation intent in one
database transaction. The initial payment refund state is PENDING. Neither app
request contacts a payment or wallet provider, and neither decision means the
customer has received a refund.

`food.PostgresService.RecoverCompensations(ctx, limit)` claims at most 100 due
intents under short leases using SKIP LOCKED. A crashed claimant becomes eligible
after one minute. Failed or unresolved attempts use bounded exponential retry
delays; the next attempt reads the payment authority before deciding an action.
The worker uses a tenant/country/customer/order-derived wallet reversal key.

Captured external payments use RequestRefundOnce. A persisted REFUND_REQUESTED,
REFUND_SUBMITTED or REFUND_FAILED outcome is never submitted again automatically.
An ambiguous transport result becomes RECONCILIATION_REQUIRED and stays pending
until a signed callback or provider reconciliation supplies the actual outcome.
Only an authoritative full REFUNDED outcome marks REFUNDED; uncaptured payments
mark CANCELLED after payment cancellation. Partial or mismatched payment links
fail closed for reconciliation. Food receipts preserve the actual payment
status rather than treating submission as settlement.

Wallet-only orders reverse their original ledger debit through the wallet
authority. Successful reversal marks WALLET_REVERSED while preserving captured
payment history. No external provider refund is invented for that ledger credit.
Restarts use the same reversal key and accept an already-reversed result.

Migration food/000004 creates only the intent table and index. It does not backfill
historical rejected orders or issue refunds. Historical reconciliation requires
provider and ledger evidence. Rollback refuses to discard unfinished intents.
The in-memory food service remains a synthetic fixture; production uses the
PostgreSQL service and its financial authorities.

Verification covers rejection commit before provider access, restart and lease
recovery, one ambiguous provider submission, later authoritative settlement,
uncaptured timeout cancellation, wallet reversal across a lost food receipt,
tenant isolation, replay and refusal to roll back pending work. All tests use
synthetic providers and an isolated local PostgreSQL database.
