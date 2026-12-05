# Reviewed service-booking tender

New service bookings can allocate the amount due now between reward points, monetary-wallet money and the country-supported hosted provider. `SetMonetaryWallet` enables this authorization mode; readiness requires the booking reviewed-term projection, both wallet deadline authorities, and the supplier-terms authorizer. It must be enabled only with the paired migration cohort. Existing immutable booking intents recover under their original legacy representation.

## Consent and money

`POST /v1/service-slot-holds/{hold_id}/tender-quote` reads an owned active hold and returns an exact points / money / provider allocation, a fingerprint and the original hold expiry. It creates no booking payment or purchase debit. The create request echoes the held price fingerprint, tender fingerprint and selected point/cash quantities. The server recomputes the accepted vendor tier, redemption rate, conversion, offering price and due-now amount before committing an immutable creation intent. Neither a caller-supplied gross amount nor an old-shaped wallet request can bypass the review.

`FULL` purchases the full original service price; `ADVANCE` purchases only its original deposit. The point-redemption cap applies to that actual due-now amount, never to an unpaid future balance. For a synthetic 50000-minor service with a 10000-minor deposit, an allocation of 2000 points-value + 3000 wallet money + 5000 provider money pays exactly the 10000 deposit. The separately consented hosted final balance remains 40000.

The original intent precedes all independent effects. Points use `RedeemBefore`, cash uses the source-scoped `CashPurchase` deadline protocol, and the external receipt is exactly the remaining provider amount. Fully internal tender records a zero-amount `WALLET` payment receipt, never a fictional provider charge or a gross wallet invoice. Capacity counters do not change a held owner's financial fingerprint.

## Recovery and refunds

Stable authority-owned keys and persisted progress recover lost point/cash/payment acknowledgements across process restarts. Cash reservation, commitment and refunds are correlated to the original `BOOKING` source, customer, currency, amount and deadline. A provider receipt cannot publish a booking unless its original point and cash debit facts match. Unknown financial outcomes keep the intent and capacity reserved; retrying uses the same authorization. An expired unpaid intent first returns original debits and then durably releases the hold. Expiry never creates a second provider charge.

Customer cancellation and provider rejection first persist the source decision. Recovery returns exactly the original points and remaining original cash debit, and requests only the original external refund. A zero-provider receipt does not invoke an external refund. Lost refund acknowledgements preserve idempotent recovery and provider refund state; the application does not claim a settled bank refund from an operator flag.

The mobile app saves the original hold, reviewed breakdown, address reference and stable request key to an encrypted, authenticated-account-scoped journal before sending the create request. Restart recovery can resend this original request after its expiry; it cannot authorize a fresh charge. Corrupt journals block new purchases. Session closure purges the scoped journal, rejects late writes and prevents an old response from clearing a subsequent session's journal.

## Final balance and accounting

`booking.reviewed_purchase_terms` validates immutable purchased terms and exact provider face value. `booking.franchise_cash_tenders` exposes only the original scoped cash amount and debit reference. Revenue and supplier accounting independently verify actual unreversed point debits, cash debits and their live funding, captured provider receipts and the original full-price agreement. An advance alone cannot fund the full supplier liability. The original deposit's reversed points, cash return, funding reversal or mismatched evidence blocks final-balance initialization before any provider call.

## Paired rollout and validation

The acceptance cohort is the frozen 191-migration source plus Food 000011, Booking 000014 and Wallet 000008 (194 total). Food 000011 is included because the shared independent source reader consumes both reviewed-tender projections. No unrelated social, advertising or geographic-discovery work is required. This implementation does not apply migrations, restart the local demo or call a real provider.

The real PostgreSQL gate is `TestPostgresBookingReviewedMixedTenderRecoveryAndOriginalAccounting`, enabled by `BOOKING_CASH_TENDER_DATABASE_TEST_URL` and a disposable local database. It uses restricted booking, payment, wallet, fulfillment and admin runtimes with actual governed synthetic supplier terms, signed synthetic payment receipts and production booking lifecycle methods. It covers stale/cross-owner review, deposit point caps, lost reserve/commit/refund acknowledgements, expiry compensation, concurrent distinct booking spending, revoked/mismatched deposit evidence, full internal/mixed tender, advance final capture and the actual supplier accrual producer. Mobile focused tests cover exact decoding, consent before submission, response mismatch, restart and encrypted journal recovery, session races and 200% text scaling.
