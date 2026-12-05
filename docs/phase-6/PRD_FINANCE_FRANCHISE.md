# PRD financial rules and franchise implementation

Updated 4 November 2026. This records source implementation and laptop validation;
it is not production or live bank acceptance. The supplied eleven-page PRD is the
requirements source. Earlier client reports describe the preceding baseline.

## Versioned financial baseline

`internal/financial` owns the `prd-finance-v1` integer calculations. Monetary
values use currency minor units, with overflow checks and safe JSON limits.
Charges round half up; redemption caps and franchise pools round down. Sorted
holder references receive pool remainders, preserving every paise.

The contradictory supplier example is resolved by its stated formula:
MRP ₹129 − discount ₹7 = ₹122; commission 12% of MRP = ₹15.48;
supplier payable ₹122 − ₹15.48 = **₹106.52**, rather than the printed ₹113.52.
Platform fee ₹50 plus 18% fee GST ₹9 produces customer payable ₹181.
The PRD product tax disclosure is not charged a second time on its inclusive price.
This is a PRD acceptance calculation, not an assertion about tax treatment in every
country or contract.

Versioned supplier settlement uses that withholding rule. Existing policies retain
their historical commission-tax deduction. Publishing the franchise baseline does
not change checkout prices, existing orders, tax configuration or purchased terms.
Checkout commercial policy must explicitly select the new version to use its tier
validation and supplier calculation.

The eight canonical vendor tiers enforce their published redemption ranges under
this version. Local Basic/Standard/Premium use 1–2%, Bronze 20%, Silver 20–30%,
Gold 30%, Platinum 30–40% and Diamond 40%. Therefore 1% of ₹1,000 is ₹10;
₹20 requires the explicit 2% rate. Exact tier geographic eligibility is implemented by `internal/commercialgeo`,
using approved source revisions, evidence-backed coordinates and the canonical
organization geography. New PRD placement revalidates snapshots atomically. Large cart discount and tax allocation uses a
128-bit intermediate product, avoiding silent signed-integer overflow.

## Franchise authority and accounting

The admin service integrates `internal/franchise` into governed operations.
Every mutation requires the franchise capability, fresh MFA and an independent
approver in the same tenant and country. Command receipts and domain changes
commit together. Concurrent identical retries have one effect; changed retries,
self-approval and cross-country access fail.

- Master → Mini → Micro parents, postal containment, disjoint Micro postal codes,
  maximum child counts, and default 200/20/5 km radii are enforced. Radius changes
  require the current revision and preserve parent/child radius bounds. An affected
  network cannot close until each Mini has four Micro centres, each Master has ten
  Mini centres, and children cover the parent's postal assignments.
- A licence grant requires an existing active scoped account, verified evidence,
  an effective date and independent approval. Licence eligibility is evaluated at
  the exclusive period end: `valid_from < end`, with no earlier expiry. Revocation
  after a period end does not rewrite that period's eligibility.
- Cost records recognize completed **catalog orders, food orders and service
  bookings** through source-kind/source-ID authority and the exact settled
  payment receipt. Booking recognition also requires immutable original purchase
  terms and the verified final balance when an advance was collected. COD requires complete cash collection. Pending or allocated
  refunds cannot fund a close. Revenue cannot be supplied by the browser.
- Costs are disjoint COGS, additional supplier payables, operating expenses,
  delivery subsidies and taxes. A correction requires the current revision,
  preserves the old record and evidence, and retains its approved command. An
  affected posted statement must be reversed before costs can change.
- Closing an explicit half-open interval requires every completed supported source
  in that interval to have verified costs and a settled receipt. It never silently
  excludes an incomplete source. Overlapping posted periods and duplicate source
  claims are rejected. Queries and inserts are batched; the initial close limit is
  100,000 sources and 100,000 holder entries per operation.
- Each territory receives its own net profit calculation. Micro, Mini and Master
  pools receive 8%, 9% and 7%, respectively. A territory loss generates no positive
  pool. Eligible holders share the relevant centre's pool equally. Empty pools
  remain unallocated liabilities, rather than platform income. Losses remain in
  statement accounting, including losses across sibling territories.
- Posted statements and accrual entries are immutable. Reversal writes exact
  negative entries and releases source claims for an explicit replacement close.
  Later changes to payment/order authority flag a posted statement for review;
  the admin summary excludes flagged statements from recognized profit.

The allocation ledger represents **accrued entitlement**. `internal/franchisepayout`
separately reserves available accrued balances and submits an immutable transfer
only to a currently licensed holder's verified hosted bank destination. Only an
authenticated, nonce-bound provider receipt with exact scoped terms establishes
bank-paid status. Unknown outcomes remain reserved across retries and restarts;
there is no operator-controlled “mark paid” endpoint. Verified paid value never
moves backwards. A later earnings reversal records debt and blocks further spend;
it does not invent a bank clawback. Live provider credentials and bank acceptance
are still external release requirements; no real transfer has been made locally.

Earned revenue includes original verified reward-point tender at its purchased
conversion and excludes pending/refunded/disputed funding. Source claims are
composite `(source_kind, source_id)` and reject reused funding authorities. Current
sources are CATALOG, FOOD and BOOKING; advertising and unsupported revenue must
not be described as included platform profit. Monetary-wallet purchase recognition
is being integrated separately; deposits remain customer liabilities and cannot
fund franchise earnings by themselves.

## Operator workflow

`/franchise` shows the network, latest 1,000 licences, latest 100 cost records,
latest 100 statement summaries and latest 500 ledger entries. Every operation is
submitted to the existing independent approval queue. The page supports rule
publication, centres, revisioned radii, licence grant/revocation, costs/corrections,
period close and reversal. Amount entry converts exact decimal strings to minor
units. The paired OpenAPI contract and runtime response validation include all
these read models. Large source-order arrays stay out of statement list responses.

The laptop workspace deliberately contains no fabricated franchise income,
licensees or payout claims. Financial acceptance fixtures run in independently
created, disposable databases with the actual restricted admin database role.
No test financial fixtures are inserted into the laptop demonstration database.

## Historical financial-baseline validation

The counts below describe the preceding 129-migration baseline, not the current
expanded working tree. Current module evidence is tracked in
`../phase-7/PRD_OPERATIONAL_AUTHORITY.md`.


- Full backend `make verify`: formatting, vet, tests, contracts, migration checks
  and builds. There are 129 service-owned migrations in this revision.
- Financial package: race-enabled tests and **97.1% statement coverage**, including
  PRD arithmetic, eight tier ranges, invalid inputs, rounding, conservation,
  supplier-policy compatibility and large cart allocation.
- All **24 required PostgreSQL authority gates** execute without skips. Franchise
  cases cover four verified Master holders, the ₹1,00,000 net-profit example,
  complete network requirements, concurrent replay, restart, country isolation,
  independent fresh-MFA approval, radius/cost revisions, cost history, reversal,
  replacement close and changed payment authority.
- The two new revision/history migrations execute down and up within disposable
  PostgreSQL transactions. The franchise HTTP tests reject missing sessions,
  missing MFA and missing capabilities, and ignore client-supplied country/tenant
  parameters in favour of the authenticated server scope.
- Admin `npm run verify`: **71 tests**, coverage thresholds, lint, types, generated
  API bindings and production bundle.
- Admin browser validation: **13 tests pass** across desktop and mobile projects;
  the desktop copy of one mobile-only test is intentionally skipped. The finance
  forms have no serious/critical axe findings and no horizontal page overflow.
- Mobile workspace: **460 tests in 11 suites**, complete analysis, contracts,
  formatting and existing source/release policy checks. macOS and pinned Linux
  design tests pass against 12 visual baselines per platform.
- All three iOS simulator development builds and all three Android development
  APKs build with the native branding assets. The running iOS simulator uses real
  local backend services and synthetic demonstration identities.

Reproduction: use `deploy/local/CLIENT_DEMO.md` for local startup; run
`make test-authority-integration` with a disposable local database URL for the
authority matrix. The startup helper uses protected local secrets, not report
attachments. New additive fulfillment migrations are `000012` and `000013`.

## Current continuation

Catalog/food/booking revenue, hosted final booking balances, verified franchise
payout orchestration, bank destination verification, reporting/geography,
configurable live administrative access, participant lifecycle and notification
eligibility have since been implemented and validated in isolated PostgreSQL
acceptance gates. The local demo is upgraded additively without fabricated
financial fixtures. See the phase-7 checkpoint for current rollout and remaining
money-wallet, warehouse, classified/social, advertising and release acceptance.
