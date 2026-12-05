# Verified franchise payout boundary

This package reserves reconciled franchise entitlements before it contacts an
external payout bridge. Only independently approved `REQUEST_PAYOUT`,
`CANCEL_PAYOUT`, and `RETRY_PAYOUT` commands enter through `Apply`.

`CANCEL_PAYOUT` can release a reservation only before dispatch has ever started.
`RETRY_PAYOUT` rechecks a pre-dispatch review or resumes authenticated status
polling of an existing transfer. It never changes the authorized payee, currency,
amount, hosted verification or beneficiary token. It can also recheck a terminal
provider result; prior verified paid cash remains counted throughout that check.
If the payout already holds verified cash and requires reconciliation, approval
leaves the hold in place during status polling. An exact replay of conflicting
evidence preserves the paid state and hold. The current claimed recheck may
clear the hold once a signed success confirms the same settlement reference.

## Hosted bank authority

A destination must come from `bankverification.franchise_destinations`, which
contains only explicitly hosted `FRANCHISE` verifications. Vendor/rider
verifications are not substituted. Current scoped licence and active identity
are checked at request and before the initial external effect. The bridge must
freshly verify the same holder, tenant, country, bank reference, hosted session,
provider verification reference and opaque beneficiary token, including the
holder-name match. A missing provider or destination fails closed. No account
number, bank credential or caller-supplied beneficiary token enters this API.

## Bridge HTTP contract

Requests use a protected bearer credential and these JSON endpoints:

- `POST /v1/franchise-payout-destinations/verify`: `Destination` →
  `DestinationProof` with `verified=true`, `name_matched=true` and the matching
  holder name. All destination correlation fields must echo exactly.
- `POST /v1/franchise-payouts/lookup`: `Transfer` → `Receipt`, located by the
  payout's stable client reference, not merely an operator bank reference.
- `POST /v1/franchise-payouts`: `Transfer` → `Receipt`, with
  `Idempotency-Key: franchise-payout:<payout UUID>`.

The bridge must enforce that idempotency key atomically across concurrent calls
and process restarts. Its lookup is authoritative and includes previously
accepted transfers even if their submit response was lost. The bridge must not
interpret an accepted or pending transfer as settled. Only a verified final bank
settlement produces `SUCCEEDED` with a settlement reference. A final `FAILED`
means no money was paid. A signed `NOT_FOUND` has sequence zero and empty receipt,
provider and settlement references. It does not release an uncertain reservation.

Every request includes a fresh 32-byte hex `X-P4U-Request-Nonce`. Successful JSON
responses must include `X-P4U-Receipt-Signature`, computed as:

```
v1=<hex HMAC-SHA256(secret,
  nonce + "\n" + method + "\n" + path + "\n" + status + "\n" + exact_body_bytes)>
```

`ReceiptSignature` implements this formula for bridge integration. Nonces bind
proof to its request, blocking replay across calls, methods and endpoints. The
client rejects redirects, malformed/oversized JSON, unknown fields, extra JSON
documents, missing signatures and changed correlation fields. HTTPS is required;
plain HTTP is permitted only on a loopback development endpoint. The HMAC secret
must have at least 32 bytes. Request timeout is bounded to 15 seconds.

`Transfer` contains the authorized destination plus `payout_id`, `amount_minor`,
and `currency`. `Receipt` echoes it and adds globally unique bridge
`provider_reference` and `receipt_id`, monotonically increasing `sequence`,
`status` (`NOT_FOUND`, `PENDING`, `SUCCEEDED`, `FAILED`), and a bank
`settlement_reference` for success. A sequence's financial contents are immutable.
The bridge must prefix native provider references when aggregating networks so
they remain globally unique.

## Money and recovery invariants

Reservation, source preflight and receipt accounting use the same tenant/country
advisory lock as franchise close and reversal. Eligibility comes from current
completion, payment, tender, approved costs and statement source claims through
the franchise package's bulk validator. Source-backed positive accruals are
reduced by paid cash and every unresolved reservation. Source changes or debt
block new spending. Each account is bounded to 1,000 contributing batch groups.

The worker durably records dispatch before it makes a transfer call. Leases can
expire and workers can restart; recovery first looks up the same authorized
transfer. An uncertain response retains the full reservation. Accepted transfer
references can never be silently resubmitted if lookup later claims not found.

Only a fully authenticated correlated terminal receipt marks cash paid. Receipt
JSON, sequence and canonical hash are immutable. Provider reference reuse or
contradictory events append anomaly hashes. `verified_paid_minor` never decreases,
including during an approved status recheck. A statement reversal after bank
payment exposes debt/reconciliation and does not pretend to claw money back.

The workspace exposes bounded accounts/payouts, verified holder names and opaque
bank references, with `can_cancel`/`can_retry` flags. Opaque provider beneficiary
tokens and hosted verification provider IDs remain internal. Readiness checks the
database independently of provider configuration, which is explicit in the UI.

## Validation

`go test -race ./internal/franchisepayout` covers HTTP authentication and rejection
of replay/scope/amount/destination changes. The mandatory PostgreSQL authority
case is `TestPostgresFranchiseVerifiedPayoutRecoveryReplayIsolationAndDebt`, using
`FRANCHISE_PAYOUT_DATABASE_TEST_URL` in an independently created disposable DB.
It constructs a real franchise network, closes verified catalog profit, then
tests reservation, concurrency, lost acknowledgements, process restart, lease
expiry, bank changes, reversal, debt and independent recheck behavior with the
restricted admin database role. No live transfer is made by these tests.

Live bank integration, protected keys and end-to-end provider sandbox evidence
remain external release acceptance; local synthetic receipts do not establish
that acceptance.
