# Food original purchase tender

With `SetMonetaryWallet` installed, new purchases use independent reward points,
monetary wallet funds and an exact external remainder. The optional setter stays
unset during an unpaired rollout. Its readiness requires wallet migrations7+8 and
Food migration11; franchise/settlement readers must deploy with the new view.

`POST /v1/food-carts/{cart_id}/tender-quote` is an authenticated customer preview.
It accepts whole `wallet_points` and `cash_wallet_minor`, changes no purchase
balance, and returns a scoped fingerprint, cart revision, expiry and exact gross,
points value, monetary wallet value and external remainder. Available balances
are checked for the preview and are independently checked by the actual ledgers.
The final creation echoes the reviewed fingerprint, revision and selections.
The server recomputes the original governed policy and conversion in its durable
authorization transaction before reserving/debiting or initializing payment.
Any changed policy, conversion or cart terms requires another customer review.

The point cap applies to the original item subtotal, excluding delivery and tax.
It requires the explicit accepted tier rate; missing point terms block new point
spending while allowing zero-point bank/cash choices. An old-shaped new WALLET
request cannot bypass that cap. Historical already durable intents retain their
original purchased representation and recover without current-policy repricing.

The original intent precedes every independent effect. Cash reserve/commit and reward RedeemBefore must
honor immutable consent expiry after account and credit-lot lock waits. New
points authorizations require deadline-aware wallet readiness; old-shaped new
WALLET calls cannot bypass the bank-only unpaired rollout. Cash-only purchases
do not require an unused reward-points service. Lost acknowledgements
are read by source identity and exact scope, amount, currency and deadline. A zero
external remainder uses a zero-value WALLET receipt with independent cash/points
authority. It never turns that receipt into bank cash or treats a cash deposit as
earned revenue.

Rejection/timeout decisions recover through the durable compensation queue. They
return only the remaining original cash debit, reverse the exact original points
debit and refund only the original external remainder. Unknown provider refunds
remain pending. Cash-only compensation reports INTERNAL_TENDER_RETURNED and does
not fabricate a provider refund. Source readers independently match original
customer terms and actual tender; malformed new snapshots remain visible and
ineligible. A later cash/points/provider return invalidates payout funding without
erasing historical supplier cash or the original ledger.

Acceptance: `TestPostgresFoodReviewedMixedTenderRecoversAndReturnsExactOriginalMoney`
uses `FOOD_CASH_TENDER_DATABASE_TEST_URL` with disposable PostgreSQL, real restricted
runtime roles, signed synthetic funding/capture/refund receipts, lost ACK windows,
point caps, stale reviews, partial/cumulative returns, zero-external payments and
completed source/payable proof.

The mobile client persists original consent in an authenticated-scope encrypted
pending-purchase journal before sending the placement request. A killed process
restores the original cart, point/cash selection, method, fingerprint and command;
it does not reprice or create consent after expiry. Bank-only commands retain
the same protection without inventing a reviewed quote. Corrupt/expired encrypted
records remain present and block new payment. Only an exact acknowledged order,
definitive rejected/cancelled authorization or logout/account-switch purge clears
pending context. Late writes and acknowledgements from a closed session cannot
recreate or erase a new session's record. The customer Food screen offers recovery.

The additional NG authority gate
`TestPostgresFoodNigeriaTenderUsesActualNGNPaystackAndScopedLedgers` uses
`FOOD_CASH_NG_TENDER_DATABASE_TEST_URL`. It binds actual NGN Paystack receipts,
points, cash spend, vendor original terms and restricted earned-source readers;
cross-country/tenant and wrong-provider attempts fail before purchase effects.
The focused Food gates run against a copied191 cohort plus only Food11, Wallet8
and the paired Booking14 migration. No production/demo database is modified.
