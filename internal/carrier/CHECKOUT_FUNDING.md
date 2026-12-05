# Carrier checkout funding

The schema 336 candidate extends standard vendor-managed Product shipping to
original reward points, Cash Wallet and an optional hosted remainder. It preserves
the existing signed consignment observation, independent fresh-MFA approval,
current vendor authority, isolated callback writer and atomic Ordering delivery
acknowledgement. Q-Commerce and COD remain separate fulfillment paths.

The cohort consists of Commerce 27, Payment 22, Ordering 29, Fulfillment 40 and
Wallet 16. Apply the complete cohort in the established service migration order.
No historical migration is modified. This source is staged; schema 331 is the
accepted laptop checkpoint until a separately validated rollout occurs.

## Original funding and current eligibility

Hosted-only orders retain their existing `hosted-capture-v1` receipt and digest.
Mixed or wallet-only orders use `checkout-tender-v1`. The authorization table's
existing `capture_sha256` field stores that version's original funding digest;
neither digest nor provider credentials are returned to the mobile app.

The Commerce owner matches the exact completed placement intent, original quote,
PLACE receipt, payment, inventory reservation, checkout snapshot and progress.
Money must conserve across hosted currency, points and Cash Wallet. Points bind
the original consent deadline, conversion, debit and allocated lots. Cash binds
the original reserve/commit commands, authorization deadline and debit. A zero
hosted remainder requires the exact original zero-value WALLET payment marker.

The Cash Wallet proof checks current reconciled account and provider funding
facts separately from its immutable purchase digest. Unrelated valid purchases,
top-ups and reservations do not change that digest. Pending refunds, debt,
funding holds, ledger/revision drift or an original debit refund prevent a new
shipping authorization or delivery acknowledgement. Uncredited pending top-ups
do not invalidate already funded purchases. Recovery uses verified original
funding and must not create another debit, binding or notification.

Every new approval, unbound Vendor handoff read, binding and delivery
acknowledgement uses the same source-owned funding checks. Each merchant shipment
retains its original allocations and independent custody. A sibling merchant's
state does not change when one carrier shipment is acknowledged.

## Runtime and rollback

Production Transaction configuration requires the complete checkout-funding
readiness chain whenever carrier delivery is enabled. Admin's carrier approval
transaction uses its restricted Admin-role pool, including for a login that also
inherits audit permissions. Missing owner-function or funding-projection grants
fail readiness. Application runtimes cannot inspect the private financial proof
tables or issue the proof functions directly.

The old hosted-only binding fallback exists for historical migration fixtures.
Current production activation requires the new readiness chain and cannot select
that fallback. Signed provider observation and callback acceptance remain separate
deployment requirements; the carrier execution flags remain off locally.

An empty cohort, or a cohort containing only original hosted-only bindings, can
be downgraded and upgraded. Every Down migration refuses after a
`checkout-tender-v1` binding exists. Such financial history requires roll-forward
repair; removal of the original verifier would strand delivery recovery. Binding
transactions hold a shared cohort lock before verifying any funding. Every Down
migration holds its exclusive counterpart through the history check and DDL,
so an in-flight binding cannot commit after a history-free downgrade check.

## Validation

The authority runner includes:

- `CARRIER_GOVERNED_APPROVAL`: existing hosted-only signed Vendor and carrier
  journey, including a populated hosted-only downgrade/upgrade rehearsal.
- `CARRIER_CHECKOUT_FUNDING`: six points/Cash Wallet/hosted combinations for both
  singleton and multi-merchant purchases, original proof stability, foreign scope
  refusal, changed consent/receipts/progress, funding holds, account drift,
  populated rollback refusal and exactly-once delivery side effects.
- `CARRIER_FUNDING_DOWN_RACE`: a real paid binding pauses before insertion while
  the downgrade waits; the committed binding then makes the downgrade refuse.
- `CARRIER_FUNDING_READINESS`: empty downgrade/upgrade and independently revoked
  source-owner grants.
- `ADVERTISING_GEOGRAPHY_STARTUP`: inherited Admin login remains excluded from
  exact-role operations until the dedicated restricted pool is selected.

With the optional `P4U_VENDOR_CARRIER_MOBILE_RUNNER` fixture, the actual Flutter
API client and controller recover one committed handoff after the fixture
substitutes a 503 response. A fresh controller reads the same receipt after one
POST. These host Flutter wire checks are not native emulator qualification.
