# Physical corrections to split advertising bank credits

The India accounting flow records a settled debit against one actual child
credit of an independently confirmed split remittance. Amounts use INR minor
units. The original publisher earning, complete credit inventory and actual
bank movements remain immutable.

## Runtime and approval

`ADVERTISING_SPLIT_CREDIT_DEBITS_ENABLED` defaults off. Enabling it requires
the complete independent publisher and bank configuration under
`ADVERTISING_CASH_RECONCILIATION_ENABLED`, an India account binding and the
configuration-33 owner cohort. It does not require new split settlements to be
enabled. `ADVERTISING_SPLIT_CREDIT_SETTLEMENTS_ENABLED` and
`ADVERTISING_CASH_ADJUSTMENTS_ENABLED` remain separate controls.

Submit a `POLICY` operation with action `RECONCILE_AD_SPLIT_CREDIT_DEBIT`, the
original split settlement change ID as `target_id`, a review reason and only:

```json
{
  "publisher_adjustment_reference": "publisher:physical-correction-001",
  "bank_debit_reference": "bank:physical-debit-001"
}
```

Both administrators need fresh MFA and current Program Setup Publish permission.
A different administrator approves the exact proposal revision. A distinct
binding namespace protects the account and source configuration without
changing previous proposal fingerprints. The backend obtains the amount and
original child credit from independently authenticated evidence. Requests cannot
supply an amount, bank account or original transfer reference.

The publisher uses the existing `FINAL_NEGATIVE_ADJUSTMENT` lookup protocol;
the bank uses `SETTLED_DEBIT`. The bank evidence must identify one actual
original child credit. A bundle confirmation cannot stand in for that credit.
Canonical signed claims retain nanosecond precision; database display metadata
uses microseconds. Both independent hashes and exact effective ordering are
checked by Go and the owner functions.

## Accounting and recovery

One guarded transaction reserves the global evidence identities, enforces the
child's unconsumed physical cash and the parent's remaining accounting earnings,
appends immutable private lineage and finalizes the approval/audit. Source I/O
occurs after releasing the preflight connection. Concurrent corrections cannot
spend the same credit capacity. Rejection, permission withdrawal or an approval
revision change during lookup prevents all ledger effects.

Exact committed commands recover during either evidence bridge's outage without
re-reading sources or running the approval finalizer again. Recovery still
requires current authority. A changed command or reused physical source cannot
create another debit. Corrections do not create ordinary bank-credit rows or
convert later netted recoveries into physical debits.

The physical correction invalidates the original geographic attribution until
new independent evidence accounts for every debit and later recovery. Current
franchise costs and statement reversal/reapproval remain required. Paid or
unknown payouts retain disputed debt; reconciliation recovers the original
transfer rather than sending another transfer. Missing private debit lineage
makes the affected earnings and retained payout ineligible.

## Operator history

`GET /admin/api/v1/advertising/split-credit-debits` requires
`original_change_id` and optionally `before_change_id`. Current Program Setup
Read permission is checked inside the read transaction and before returning.
Responses are scoped to the current tenant and country, use exact decimal-string
INR amounts and contain at most 50 entries.

Each `original_credit_id` matches the stable opaque ID in the original actual
bank-credit inventory. Raw publisher/bank references, evidence bodies and the
private capacity ledger are absent. History remains readable when execution is
off or the evidence readers are unavailable. Cursors from another original or
country are refused. Admin shows these physical debits separately from later
settlement recoveries and displays financial times in Asia/Kolkata / IST.

The independent owner, signed-startup, governed HTTP, geographic, franchise and
payout tests are registered in `scripts/verify-authority-integration.py`.
Synthetic evidence establishes local behavior; real India bridge acceptance,
separate fee/tax evidence and release acceptance remain separate gates.
