# Per-shipment cash collection

The payment authority registers the complete immutable COD split before a
mixed-merchant shipment can be delivered or rejected. Each allocation is bound
to tenant, country, customer, payment and shipment. Its amount and currency must
match the order's allocated amount due; the complete split must equal the
original payment amount. Registration retries must supply the same complete set.

`RegisterCODAllocations` records all allocations as `PENDING` under the payment
row lock. `SettleCODAllocation` changes one allocation to `COLLECTED` after an
assigned rider's explicit cash receipt, or to `CANCELLED` for an uncollected
rejected shipment. A repeated identical decision is a read. The opposite
terminal decision, another amount, or another scope cannot rewrite the receipt.
Concurrent collection/cancellation serialize on the payment row.

One collected shipment does not mark the complete order paid. The payment stays
`AUTHORISATION_PENDING` until every allocation is terminal. It then becomes
`CAPTURED` if any cash allocation was collected, or `CANCELLED` if none was
collected. The immutable original payment amount remains unchanged; separate
`cod_collected_amount` and `cod_cancelled_amount` expose the actual split.
Whole-payment COD collection and uncaptured cancellation cannot bypass a
registered split. Refunds must use the actual collection authority, rather than
treating the original amount as cash received.

The rider receives the immutable `cod_amount` on the assigned delivery task.
The mobile proof dialog displays that amount and requires an explicit cash
received checkbox before submitting a positive COD delivery. Its command carries
only `cash_collected: true`, never a caller-supplied amount. Photo and OTP or
signature requirements still apply. An offline retry preserves the cash receipt
along with the task-bound evidence; neither the app nor a provider-return screen
can infer cash receipt from delivery status alone.

Payment migration 5 adds the allocation ledger and collection/cancellation
totals. It does not infer cash collection for historical orders. Its rollback
refuses to discard allocation history. Local PostgreSQL race tests cover exact
sum registration, immutable replay, scope denial, duplicate collection, competing
cash decisions, partial collection, cancellation, restart and legacy bypass
denial. Mobile tests cover required confirmation, no unexpected cash receipt,
offline preservation, API amount substitution avoidance, and the actual proof
dialog. Physical collection and cash reconciliation remain operational acceptance
checks; these tests use synthetic receipts only.
