# Advertising fee and tax evidence

This is a staged India evidence, owner, revenue and governed Admin integration.
Signed evidence, exact original correlation, immutable approval receipts,
private revision history, current geographic/franchise/payout authority and
independent operator approval are implemented. Full paired release qualification
and protected restore remain necessary before activation. The running laptop
stays on the accepted paired schema-351 release. Reading these records does not
write money, recognize earnings, approve costs or initiate a payout.

## Evidence and accounting components

The PRD's platform-fee GST formula does not define an advertising withholding
rate. Google distinguishes earnings, payments, adjustments and tax entries in
[payment history](https://support.google.com/adsense/answer/12496700?hl=en).
AdMob describes fees and adjustments separately in its
[payment transactions](https://support.google.com/admob/answer/2772140?hl=en-IN).
This reader therefore records explicit evidenced amounts and classifications;
it does not infer a tax rate, exemption or credit from the India market setting.

`FeeTaxStatementClaims` binds the full original publisher and account evidence
hashes, actual cash, original accounting basis, credit count and exact original
timestamps. One complete model supports ordinary, netted, zero-cash and split
originals. It uses **IN / INR**. Charges have unique line references, document
references, assessment times, kinds and explicit accounting treatments:

- `FEE / EXPENSE` records a fee already withheld from the settlement.
- `TAX / EXPENSE` records a tax classified as an expense.
- `TAX / RECOVERABLE_ASSET` discloses an explicitly classified receivable.

Tax lines include the document's tax jurisdiction. A tax jurisdiction is source
evidence; it does not create another product market. No raw tax ID, routing
number, account number or attachment URL belongs in these reference fields.

The statement conserves:

```text
gross = actual cash + original recovered corrections
        + fee expenses + tax expenses + recoverable tax assets
```

`NetAfterExpenseMinor` is an arithmetic component, not bank cash or payout
authority. The independent confirmation must bind the complete statement hash,
its publisher and an explicit accounting-policy reference. Its supported
recognition basis is `NET_SETTLED_CASH`, preserving the existing settlement-backed
revenue basis. A recoverable tax asset cannot silently become franchise cash.
Fees already removed from this basis must not be deducted a second time as
additional operating costs. Current corrections and additional costs remain
separate from the original disclosure.

## Source protocol

The existing independently configured publisher and account authorities supply:

- `/v1/advertising-cash/fee-tax-statements/lookup`, with status
  `FINAL_FEE_TAX_STATEMENT`.
- `/v1/advertising-cash/fee-tax-confirmations/lookup`, with status
  `FINAL_FEE_TAX_CONFIRMATION`.

The reader uses the existing nonce-bound request/response HMAC protocol, strict
typed decoding, observation windows, independent keys and restricted transport.
Responses are bounded to 64 KiB and 50 charge lines. A complete zero-cost
statement must contain `charges: []`; an omitted or null array is not verified
zero. Canonical claims sort the complete charge list and normalize timestamps
to UTC while retaining nanoseconds, including the original source timestamps.
Both hashes are separated from ordinary bank credit/debit status namespaces.

Independent Python vectors are retained in
`internal/adcashevidence/testdata/fee_tax_vectors.json`. Go validation covers
scope, classification, documents, source identity, conservation, integer limits,
exact chronology, canonical copies, changed-treatment approval mismatch and
unverifiable transport replies. These synthetic tests do not certify actual
tax treatment or a real India source provider.

## Original correlation

The staged reconciliation code now reads the exact accepted original using all
five scope fields and its immutable change ID. Ordinary publisher and bank
fingerprints are reconstructed using the statement's full timestamps and compared
with the original accepted hashes. Netted, split and zero-cash originals validate
their complete stored source claims, original hashes and linked account proof.
Microsecond display metadata cannot substitute for the signed nanosecond times.
Independent Python vectors also agree with the existing authenticated transport.

The source read rejects non-India markets, unsupported recovery or split-debit
history and missing current split-debit protections. A PostgreSQL test creates
all four original types through their restricted production APIs, checks scoped
reads, removes history/inventory inside rolled-back damage transactions and
verifies that source reads leave the actual cash and correction records intact.
The original correlation reader is internal; the Admin routes below expose only
scoped redacted approved history.

## Immutable owner records and revision handling

Draft configuration migration 34 independently verifies complete source claims,
original publisher/account digests, exact nanosecond chronology, classified
charges, conservation and the countersigned accounting policy. Its SQL hashes
match the independent Python vectors for both original receipts and fee/tax
claims. UTC time validation retains valid nanoseconds at the integer limit and
rejects rounded, noncanonical, leap-second and invalid calendar inputs.

`ApplyFeeTax` accepts two opaque source references and the expected revision.
It releases its owner connection before either authority lookup, repeats current
guards and original correlation under the shared cohort and franchise locks,
and commits the caller's approval/audit finalizer with the receipt. The database
sets recording time and verifies the next revision and exact previous change.
A revision cannot replace a newer final source with an older one, even within
the same display microsecond. All 13 command fields participate in a separate
versioned request fingerprint; legacy cash fingerprints are unchanged.

The owner retains immutable private receipt copies, contiguous revision lineage
and purpose-specific proof occupancy. Missing or substituted public headers,
private copies, proof claims or global command claims are detected. The runtime
cannot read private tables or mutate accepted records. Readiness fails when an
immutable fence is disabled or an extra private column grant is introduced.
Private receipt comparisons use UTC, independently of a caller's IST session.
An unused cohort can roll back and reupgrade; used receipts or private lineage
prevent downgrade.

Exact replay, including historical replay after a later revision, needs current
authority and intact history but no new provider call or approval. Competing
commands can consume a reviewed revision once. Approval failure, current guard
withdrawal during lookup, or a failing final guard roll back public receipts,
private claims and approval state together.

Fee/tax proofs use a separate namespace from cash sources. An issued statement
may annotate the original opaque reference without creating another credit.
Original bank receipts, hashes and remaining correction capacity stay unchanged.
This draft migration has only been applied to disposable test databases, not
the running laptop database.

## Geographic and franchise integration

### Current geographic and franchise authority

`GeographicClaims.fee_tax` now binds the exact approved revision, both source
references/hashes, accounting policy, distinct money components and full source
timestamps. It is omitted when no fee history exists, preserving all previous
geographic fingerprints. Canonical copies preserve UTC/IST equivalence and do
not alias the original witness. The owner requires exact current facts and
rejects an allocation even one nanosecond before the independent confirmation.
Missing, substituted or older witnesses cannot become current revenue.

The witness preserves the original settlement basis before later corrections.
It does not subtract withheld costs again, increase the spendable balance by a
tax asset, or substitute corrected remaining cash for the original basis. All
four original kinds passed complete owner/geographic checks, revision changes
during lookup, historical outage replay and missing private history scenarios.
PIN identities remain stable across fee and geographic revisions.

The geographic view materializes both currentness and its claims slot before
expanding JSON lines. The 100,000-line case initially exposed repeated owner
checks. The corrected query passed the unchanged 30-second bound in **2.82
seconds**, with all 100,000 rows eligible and conserved. This is an isolated
database result, not a production load or soak certification.

Two fee revisions with unchanged settled amounts require fresh geographic
proofs and current absolute cost snapshots. Posted snapshots remain unchanged;
reversal and new approval restore the exact PRD **8% / 9% / 7%** pools. Both
ordinary payable and retained reconciliation paths reject missing fee lineage.

Paid and lost-response payout tests retain the original transfer, reservation
and paid history. A separate additional-business-cost review can reduce earned
profit and retain the resulting debt; the fee disclosure itself does not invent
a bank debit or clawback. Both scenarios recover one synthetic transfer and
preserve the original incoming cash and correction capacity.

The current focused run passed **106 race-enabled unit roots and 681 subcases**
in six test-bearing packages, and compiled the additional geography package
whose checks are integration tests. The selected **32 PostgreSQL/race roots
and 369 subcases** passed, including existing settlement, geographic, franchise
and payout compatibility. No individual test failed or skipped. The legacy
configuration-33 rollback rehearsal now includes later dependent migrations in
order, preserving the new guard cohort. Focused vet and current backend/Admin
runtime probes passed. All 702 installed SQL files remain unchanged.

## Governed operator approval and history

`ADVERTISING_FEE_TAX_STATEMENTS_ENABLED` defaults off and accepts only the exact
values `true`, `false` or empty. Enabling it requires the existing cash
reconciliation master configuration and complete independent publisher/account
authority inputs. The fee/tax scope is restricted to `IN / INR`; its command
binding uses a separate namespace while all previous action bindings stay stable.

Submit `POLICY / RECONCILE_AD_FEE_TAX_STATEMENT` to the existing governed
operations endpoint, targeting the original accepted settlement change ID.
The payload is exactly `statement_reference`, `account_confirmation_reference`
and `expected_revision`. The backend adds its binding. Operators cannot supply
amounts, classifications, tax rates, document contents or accounting policy.
Both requester and independent approver need current Program Setup Publish and
fresh MFA. Approval rechecks current source binding, original lineage and live
role authority before committing approval, audit and owner receipt atomically.

The read contracts are:

- `GET /admin/api/v1/advertising/fee-tax-statements?original_change_id=...`
  returns the current approved head and up to 50 descending immutable revisions.
  `before_change_id` must belong to that original and current tenant/country.
- `GET /admin/api/v1/advertising/fee-tax-statements/{change_id}/charges`
  returns the complete classified charge list, up to 50 lines.

Both reads require current Program Setup Read at entry and completion, use
`Cache-Control: no-store`, verify owner history, and remain available while new
execution is paused. Source, policy and document references are replaced with
opaque hashes; no raw tax IDs or bank details are returned. Missing or damaged
evidence cannot be presented as a verified empty history.

The Admin view opens from a settlement's geographic review. It keeps gross,
settled cash, recovered prior corrections, fee expense, tax expense and
recoverable tax assets separate. INR uses Indian digit grouping, and financial
dates use `Asia/Kolkata` with an explicit IST label regardless of browser zone.
Only evidence references and the approval reason are editable. An uncertain
submission retains the exact body, reviewed revision and correlation ID, freezes
conflicting navigation and permits exact retry even after a background pause.
Success requires the returned country, requester, risk, action, target, reason,
correlation and bound evidence to match. Independent approval displays the
reviewed references and prevents self approval, stale MFA or foreign scope.

The two additional PostgreSQL/race HTTP and signed-startup roots passed. They
cover role withdrawal during lookup, changed account binding, independent MFA,
parallel approvals, atomic audit, original cash preservation, signed authority
failure and exact outage recovery. Fifty new UI tests passed; the complete UI
unit run passed **483 tests** with the original coverage thresholds. The browser
journey passed on desktop and mobile-width Chromium, including exact recovery,
independent approval, zero serious/critical accessibility findings and no page
overflow. Browser tests use a US browser timezone to verify fixed IST dates.
These are synthetic local checks, not acceptance of an actual provider.

## Activation work

The complete **244-root** authority suite, frozen backend/Admin/browser release
gates and protected schema-351 restore rehearsal remain required before paired
activation. Real India source/provider acceptance remains a separate requirement
before financial execution. Live schema 351 and its execution flags are intact.
