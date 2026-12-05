# Catalog returns and retained franchise earnings

This module implements the PRD §4.2 net-profit formula using current verified
retained transaction value. The PRD requires total order value minus COGS,
supplier payables, operating expenses, delivery subsidies and taxes; it does
not authorize proportional cost recovery after a return. All five absolute
retained cost inputs therefore require explicit independent approval, including
an explicit zero. No rates or margin are inferred.

## Paired activation

The future cohort consists of accepted208 plus these four additive migrations:
ordering13, payment14, wallet11 and fulfillment22. Prior applied SQL is unchanged.
`Service.EnableRetainedReturns(ctx)` checks real owner-reader grants and writer
capabilities before enabling approvals and the worker. Its default is OFF.
Read-only preview and independently governed revocation remain available with
paired schema even if new approvals are disabled. The admin runtime, typed API
and admin page are integrated; activation requires this paired schema and an
explicit local/operator release. These source files do not enable live processing.

The consuming service uses the existing restricted `planext4u_admin_runtime`
pool. All its reads in a held transaction use that same transaction. The source
writers acquire a SHARED `franchise:<tenant>:<country>` advisory lock; approval,
replacement and existing payout reservations hold the matching EXCLUSIVE lock.
Shared source locks preserve existing nested wallet-to-payment transactions.
No provider I/O occurs in this worker.

## Integration contracts

* `PreviewRetainedReturn(ctx,tenant,country,sourceID)` returns `RetainedReturnPreview`:
  original/returned/retained minor amounts, currency, return count, exact return
  fingerprint, cost revision and authority-head revision/active flag. It exposes
  no customer, bank, wallet entry or provider receipt details.
* The independently approved executor calls `Service.ApplyRetainedGuarded` for
  `APPROVE_RETAINED_RETURN_COSTS`, target = source UUID, payload
  `RetainedCostApproval`. Required fields: source_id, expected_revision,
  expected_cost_revision, return_fingerprint, all five costs fields and
  evidence_reference. The requester and approver must differ, as for existing
  franchise operations. Publishing does not itself alter costs or earnings.
  Both administrators' live IntegrationHub permissions and the approver's MFA
  are checked again on the held accounting transaction after policy/source lock
  waits and immediately before the authority mutation. No caller-supplied roles
  or earlier dispatch decision can replace this check.
* `REVOKE_RETAINED_RETURN_COSTS` accepts source_id and expected_revision. It
  supersedes pending work and makes already-applied authority ineligible while
  preserving history and verified cash.
* `ProcessRetainedReturns(ctx,limit)` accepts 1..100 leased jobs. Schedule on a
  bounded independent worker context after explicit activation. A claimed job's
  transaction ends before processing; token and current authority are checked
  after acquiring the source/payout lock.
* `RetainedReturnJobs(ctx,tenant,country)` returns the latest100 safe job records.
  `APPLIED` means costs were applied. An empty replacement_batch_id plus
  `COSTS_APPLIED_BATCH_REQUIRES_REVIEW` means another source prevents the batch
  from being replaced. It does not claim earnings were distributed.

## Admin runtime and review

The `cmd/admin` runtime alone runs the retained-return worker using its existing
restricted admin pool. `FRANCHISE_RETAINED_RETURNS_ENABLED` defaults to `false`;
only the exact values `true` and `false` are accepted when set. The poll interval
`FRANCHISE_RETAINED_RETURNS_POLL_INTERVAL` defaults to `30s` and accepts `1s` to
`5m`. Each iteration processes at most 20 jobs under a 45-second context. Startup
and enabled readiness exercise the exact source-reader and mutation grants. Off
mode does not require the new SQL for general admin readiness.

The scoped, MFA-protected GETs are `/admin/api/v1/franchise/retained-returns`
(enabled state and latest jobs) and
`/admin/api/v1/franchise/retained-returns/{source_id}/preview`. Session tenant and
selected country are authoritative; query scope selectors are rejected. Missing
source proof is an explicit 409 review response; unavailable dependencies remain
503. Responses are `no-store` and omit private source, payment and wallet proofs.

`/franchise/retained-returns` presents exact source fingerprints and both revisions,
original/returned/retained values, five initially blank absolute cost inputs and
their draft net. Every zero must be entered deliberately. New approvals require
IntegrationHub PUBLISH; revocation requires DELETE. Both use the existing audited
independent-approval operations flow with fresh MFA, origin and CSRF checks.
Processing results distinguish costs saved, distribution replacement and review.
The page preserves verified bank-paid cash, unknown reservations and debt rather
than presenting an accounting update as a completed bank transfer.

## Accounting authority

The proof binds the original completed order and approved earned-revenue cost
snapshot to its immutable durable customer authorization. It independently
validates each original-line cumulative refund, exact provider refund allocation,
point debit/reversal and monetary-wallet command receipt. A completed compensation
journal is required. Pending, unexplained, mismatched or cross-scope receipts
remain review; source-read outages return dependency errors rather than zero.

Ordering13 issues an immutable sequence for NEW return cases. Historical NULLs
are not backfilled. They remain review because cumulative per-unit point and
money rounding cannot be reconstructed safely from tied timestamps.

Retained revenue is original earned gross minus verified returned unit value.
A full item return can retain originally nonrefundable fees. Costs are explicit
absolute inputs, and losses remain losses. Eligible posted batches are reversed
and replaced atomically using their original recipient sets, equal-sharing rules,
policy, source list and period. Internal lineage is stored only in durable
snapshots and the immutable replacement table, not the public Statement DTO.

Actual paid cash is never decreased. UNKNOWN transfers retain reservations.
Reduced entitlement appears through existing payout debt/reconciliation rules.
Generic supplier `ValidateEarnedSources` stays strict after any refund; this
franchise-only authority cannot restore the original full vendor payable.

## Recovery and limits

Authority publication, supersession/revocation and governed command replay are
durable. Cost history, revisions, original batch reversal, replacement entries,
claims and the APPLIED receipt commit in one transaction. A lost response is
resolved from the original receipt before reading fresh mutable source facts.
Another invalid source can leave costs ready while the old batch remains in
review; a later valid source application can rebuild the complete batch.
Automatic batch rebuilding is bounded to 1,000 sources and 3,000 original pools;
larger historical batches remain in explicit reconciliation review. Source
receipts are bounded to 1,000 sequential return cases per order.

Migration rollback is refused once retained cost authorities or sequenced
return cases exist. Use compatible forward binaries; do not apply SQL DOWN or
run an older reader after accepting these authorities. Missing legacy costs,
unsequenced historical returns and unsupported non-catalog return flows require
review. This slice does not invent supplier clawbacks or extend Food/Booking
item-return policy.

## Validation

`CATALOG_RETAINED_RETURN_DATABASE_TEST_URL`, package `internal/checkout`, gate
`TestPostgresCatalogRetainedReturnsRequireActualReceiptsAndAbsoluteApprovedCosts`:
actual captured mixed tender and scoped refund receipts; partial/full item
returns and retained fees; absolute cost inputs; leased lock-wait revocation;
eight workers with owner MaxConns1; replay/restart; provider-owned paid and
ambiguous transfers preserved as debt/reservations; reopened period inclusion;
source mutation locks; tampering and grant outage; historical review; migration
down/up and archival guards. All fixtures are synthetic in a disposable DB.

`internal/order` unit tests additionally cover unequal whole-point unit rounding,
exact cumulative quantities, fee retention, duplicate cases/lines, pending
returns, repricing and unsupported legacy commercial terms.

`CATALOG_RETAINED_ADMIN_DATABASE_TEST_URL`, package `internal/checkout`, gate
`TestPostgresCatalogRetainedReturnsAdminHTTPRequiresLiveApprovalAndScopedEvidence`:
actual mixed-tender purchase/return authority through the HTTP review and governed
approval routes, scoped/private reads, origin/CSRF/MFA and self-approval denial,
default-off refusal, current requester/reviewer revocation, role revocation and
MFA expiry during a transaction-bound policy lock wait, MaxConns1 processing,
receipt replay and governed revocation. Browser tests use separate synthetic
contract fixtures; they do not approve real accounting changes.
