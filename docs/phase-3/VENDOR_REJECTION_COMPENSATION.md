# Vendor rejection compensation

Updated: 2026-11-03. Applies to new product-order rejections through the authoritative
vendor queue and canonical order lifecycle.

`checkout.Service.RejectVendorOrder` records the vendor rejection. The queue must
resolve immutable vendor ownership to the actual customer scope before invoking
this internal API. PostgreSQL commits the rejection, revision/idempotency response,
notification intent and `ordering.rejection_compensations` intent atomically. An
intent insertion failure rolls back the source rejection.

`ProcessVendorRejections` leases pending intents. Independent workers cannot
process a live lease; a crash releases it by expiry. Stock restoration and wallet
reversal use stable order-based keys, so restarting after any partial side effect
does not duplicate stock or points. An uncaptured payment is cancelled; captured
external money is refunded through `RequestRefundOnce`.

Rejection accepted does not mean money refunded. The order stays `REJECTED` with
`VIEW_REFUND`/`CONTACT_SUPPORT` actions. The intent completes only when stock and
wallet are restored and payment cancellation/refund is authoritative. A zero-value
wallet-only payment has no external money to refund; the wallet reversal is the
financial authority.

## Ambiguous provider outcomes

The existing provider refund POST adapters have no demonstrated external stable
idempotency capability. Automatic compensation therefore submits only once for a
recorded refund amount, under the payment row/mutex lock. A submitted, requested,
or locally failed refund remains pending. It must be resolved by a signed provider
webhook or an approved reconciliation workflow; a transport failure is not proof
that the provider declined the refund.

Signed refund confirmation can resolve a local `REFUND_FAILED` outcome, with the
same stored amount and captured provider transaction binding. A callback that wins
the race against an HTTP response cannot be overwritten by a late submitted/failed
response. `FinalizeProviderRefund` accepts a rejected order's authoritative payment
outcome without fabricating a return case or changing the source to completed.

Unattended provider lookup/reconciliation for refunds without a callback remains
an operational acceptance requirement. This worker deliberately does not repeat
an ambiguous external refund POST to manufacture progress.

## Migration and historic orders

Ordering migration 3 adds the intent table and vendor JSON lookup index. It does
not enqueue historical rejected orders or modify their money, stock or points.
Only newly committed canonical rejections enqueue automatically. Historical
rejected orders require an audited ownership/ledger reconciliation before any
separately approved compensation/backfill. This prevents an unproven blanket
financial replay.

Rollback refuses to discard pending compensation intents. Drain or reconcile them
before reverting the schema/runtime. Monitor pending count, oldest pending age and
attempts using approved database access; worker diagnostics are generic and contain
no provider errors or private payloads.

## Evidence

- Unit and race suites cover COD cancellation, captured-money pending refunds,
  ambiguous provider errors, signed confirmation and exactly-once stock/points.
- PostgreSQL ordering tests prove atomic rejection/intent rollback, restart and
  lease recovery; stale workers cannot acknowledge a replacement lease.
- PostgreSQL payment tests prove an ambiguous refund is not resubmitted after
  restart and can resolve from a signed provider result.
- `VENDOR_REJECTION_DATABASE_TEST_URL` runs a dedicated disposable PostgreSQL test
  with real ordering, checkout links, inventory, wallet and payment services. It
  recreates the durable services after source rejection, then verifies one stock
  restoration, one wallet reversal, one payment cancellation and no repeated intent.
