# Verified advertising in franchise accounting

This source candidate extends the franchise consumer to independently verified
postal advertising cash. It does not turn Google estimates or mobile diagnostics
into earned money. Configuration 25 owns the cash allocation projection;
fulfillment 39 declares the `advertising-geography-v1` consumer contract and adds
the ADVERTISING source kind to costs, cost history and source claims.

The consumer contract has no cross-owner migration dependency. New installations
retain the established migration order. Runtime reads check the contract version
and query the real source-owned projection with the current Admin role's grants.
An installed contract with a missing source, missing grant or unsupported version
fails rather than omitting advertising. Earlier laptop schemas without the new
contract retain their existing purchase-only behavior.

## Recognition and corrections

Every original collected credit appears in the complete-period reader. Before
postal attribution it is an explicit ineligible source, so its period cannot
close. Approved attribution supplies stable postal UUIDs, original registration
time, currency, exact cash amount and an immutable authority snapshot. Revenue
is read from that projection; the operator supplies disjoint costs and evidence.
The selected Micro center must contain the attributed postal code.

Cost approval, amendment, period close, statement reconciliation, payout preflight
and retained-statement rebuilding use the same combined source reader. Supplier
payout validation deliberately keeps the purchase-only reader and rejects the
ADVERTISING kind. An advertising receipt cannot manufacture merchant payables.

A settled bank debit invalidates the old allocation. Both ordinary and retained
reconciliation then reject the affected statement. A new allocation preserves
postal UUIDs and registration dates but changes the authority snapshot. Reverse
the old statement, approve current costs for every affected postal source and
close an explicit replacement period. Earlier statements and cost history remain
intact. Removing a postal allocation requires its explicit zero line and an
approved cost record; it cannot disappear from completeness checks.

All mutations and payout reservations share the franchise scope lock with cash
credits, debits and geographic approvals. Already paid amounts remain bank-paid
facts. Reversing or reducing earnings records outstanding debt and blocks further
spending; it never fabricates a bank clawback. Unknown payouts retain their
reservation, and recovery polls the original transfer.

Fulfillment 39 can be rolled back only before advertising cost/history/claim
evidence exists. Paid or reversed financial history requires roll-forward repair.

## Validation and activation

The restricted-role PostgreSQL gates are:

- `TestPostgresFranchiseAdvertisingRecognitionAndPayoutAuthority`, with
  `FRANCHISE_REVENUE_DATABASE_TEST_URL`.
- `TestPostgresAdvertisingPayoutRecoveryAndCorrectedEarningsDebt`, with
  `FRANCHISE_PAYOUT_DATABASE_TEST_URL`.

They exercise actual cash/allocation services, franchise accounting and payout
orchestration with synthetic external authorities in disposable databases. The
first gate verifies the PRD's 8/9/7 pools and four equal Master holders. The second
uses an actual holder account, verified destination, one unknown-then-confirmed
synthetic transfer and a later earnings correction that leaves paid debt visible.
Both run with a one-connection runtime pool.

The Admin franchise contract and forms understand ADVERTISING cost records and
never submit source revenue or a catalog order alias. The next staged Admin
workflow includes geographic allocation proposals, independent approval and
paginated historical amounts/source references. See
[the allocation workflow](../adgeography/README.md). Real evidence bridges, paired
laptop rollout and production acceptance remain required. This candidate has not
enabled cash reconciliation, attribution, payouts or financial fixtures on the laptop.
