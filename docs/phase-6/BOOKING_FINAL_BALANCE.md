# Authorized service-booking final balances

The `bookingbalance` domain collects the difference between the immutable service
price and the original payment amount. A captured advance alone never proves the
full service price has been paid.

The authenticated customer reads `GET /v1/service-bookings/{booking_id}/balance`
and explicitly authorizes `POST` on that path with `expected_revision` and
`payment_method`. No client amount, customer identity, country or tenant is
accepted in the JSON body. The current methods are Razorpay for India and Paystack
for Nigeria. Provider initialization uses the authenticated payer resolver.

The authorization commits before payment creation, freezing the booking's original
payment, price, deposit, currency, method and revision. A stable payment command
survives lost acknowledgements and restart. The fifteen-minute deadline limits
initialization of a new checkout; refresh never initializes another one. Existing
provider checkouts can be resumed, and retries use the normal customer-authorized
payment retry endpoint. Cancelled or expired authorizations cannot reactivate
after a clock correction. A newer authorization has deterministic database order,
independent of tied timestamps.

Original wallet-funded advances require the exact scoped, unreversed debit linked
to the booking and the conversion rate frozen in its original creation intent.
The current points policy is never substituted. Distinct domains may share an
external source UUID, so a valid explicit debit ID does not require global
uniqueness of its source reference. Legacy records lacking original proof require
review.

Actual scoped payment receipts establish settlement. Cancellation or decline
queues compensation; only verified full refund confirmation reports `REFUNDED`.
A late capture of a cancelled checkout is refunded independently of a newer
authorized attempt. A partial refund, dispute, no-show, changed terms or invalid
original tender requires review and cannot fund franchise accounting. This flow
does not automatically adjudicate a service dispute or waive money owed.

`booking.franchise_final_balance_receipts` exposes only settled intents, including
the exact original payment and price/deposit terms. Franchise source accounting
also independently verifies current payment receipts and full price coverage.
The restricted booking runtime cannot rewrite authorized monetary terms.

The mobile booking detail shows the exact returned amounts, requires an explicit
amount-consent checkbox, resumes the existing provider checkout, and keeps pending,
review, refund and paid states separate. SDK completion alone cannot show paid;
refresh must obtain the backend's matching verified payment state. The card
supports 200% text without clipping.

Validation includes race-enabled restricted-role PostgreSQL tests for consent,
scope, concurrent replay, lost payment-reference writes, expiry/clock rollback,
superseded late capture, partial refunds, dispute holds, exact original wallet
proof, immutable terms and migration down/up. The mandatory test environment is
`BOOKING_FINAL_BALANCE_DATABASE_TEST_URL`; use the owned disposable authority
harness rather than the laptop demonstration database. Eight new mobile tests
cover DTO invariants, exact API payloads, consent, restart recovery, duplicate
submission and enlarged-text layout. Existing booking tests remain passing.

Live provider credentials, actual sandbox checkout/refund acceptance and signed
device distribution remain deployment acceptance requirements. No real money
was charged or refunded during implementation validation.

Purchased financial terms are checked by the shared `booking.purchased_booking_terms` projection before any final-balance quote or consent and before completed-source revenue recognition. The original snapshot must match row price, currency, payment mode and deposit; durable creation intents additionally bind original scope, offering terms, amount, method and payment effect. Legacy bank-funded bookings require a valid purchased snapshot; missing or malformed snapshots fail closed. Invalid completed rows remain visible with ineligible revenue so period close and existing payouts require reconciliation.
