# Collected cash refund authority

Updated: 2026-11-04.

Cash collection and cash disbursement have separate authorities. A collected COD
payment does not imply that a return has been paid back. The transaction runtime
configures a cash-refund bridge with all three protected settings together:
`CASH_REFUND_PROVIDER_URL`, `CASH_REFUND_PROVIDER_TOKEN_FILE`, and
`CASH_REFUND_WEBHOOK_KEY_FILE`. The URL requires HTTPS. The callback key contains
32–4096 bytes; it never enters mobile configuration. Missing configuration
returns payment-provider unavailable, without simulating a submitted refund.

The bridge owns verification and recipient mapping from authenticated customer
identity to a real disbursement account. Neither app nor this API accepts raw bank
details, an arbitrary destination, or a user-asserted payout success.

## Submission contract

`NewHTTPCashRefundProvider` sends `POST {baseURL}/v1/cash-refunds` with a protected
Bearer token and `Idempotency-Key: {allocation_id}`. The JSON object contains:

- `tenant_id`, `country`, `customer_id`: canonical payment owner scope.
- `payment_id`, `allocation_id`, `order_reference`: immutable obligation links.
- `amount`: `{amount_minor,currency}`, always positive integer minor units.
- `reason`: the bounded refund reason bound into the command fingerprint.

The bridge must durably deduplicate the allocation ID within canonical scope.
It must not repeat a disbursement following an ambiguous network outcome. A
200/202 response echoes every scope/link field and the exact amount, plus
`provider_refund_reference` and status `REFUND_SUBMITTED` or `REFUNDED`. The latter
requires an actual disbursement receipt, rather than a simulated bridge result.
Any changed recipient/payment/obligation/currency/amount, unknown field, missing
receipt, unexpected state or response larger than 16 KiB is rejected. Redirects
are never followed. The HTTP operation is bounded to at most 15 seconds.

## Signed outcome contract

Callbacks use `POST /v1/payments/webhooks/cash-refunds`, with
`X-Cash-Refund-Signature` equal to hex HMAC-SHA256 over the exact JSON bytes. The
body follows the payment event object and requires:

- `event_id`, `payment_id`, `tenant_id`, `country`, `customer_id`, `allocation_id`.
- `provider_reference`: the canonical `order_reference` from submission. This is
  a domain correlation reference, not a fabricated external cash transaction.
- `provider_refund_reference`: the actual bridge/provider receipt ID.
- `status`: `REFUNDED` or `REFUND_FAILED`; `amount_minor` and `currency` exactly
  match the obligation. `provider_transaction_reference` is omitted/empty.

The refund callback credential cannot assert new cash collection. Both success
and failure recheck current canonical scope, original order reference, allocation
and amount. Known receipts must match exactly. An unknown receipt can settle
only the one unresolved, matching obligation after a lost HTTP response. Event
ID replay is bound to the original body digest. A callback arriving before the
HTTP response cannot be downgraded by the later submission response.

## Collection limits and recovery

Cash refunds reserve only `cod_collected_amount`, never the original payment
amount or an uncollected/cancelled sibling allocation. A delivered parcel can be
refunded while another COD parcel is still pending. The parent payment stays
authorization-pending until those collection decisions finish. Once all decisions
are terminal, its refunded amount equals the actual collected cash that was
returned; cancelled cash is reported separately.

Legacy unallocated collection now records its actual full collection amount.
Historical `CAPTURED` status with no collection evidence is not backfilled into a
payout authority. Such records require reconciliation. Registered parcel cash
allocations cannot use legacy whole-payment refund or collection bypasses.

The refund ledger records intent before provider contact, reserves the cash cap
under the payment lock, permits only one unresolved disbursement, and never
automatically repeats an ambiguous POST. Ordering return recovery resumes local
stock/points and waits for the actual refund allocation outcome after restart.

Local unit/HTTPS-adapter and isolated PostgreSQL tests use synthetic identities,
providers and receipts. They cover canonical echo checks, missing bridge failure,
signature/scope/receipt denial, collection caps, independent sibling progress,
legacy evidence, late cash cancellation and exact callback/replay behavior.
Configured recipient verification, a real disbursement bridge, sandbox/live
provider acceptance and operational reconciliation remain release evidence.
