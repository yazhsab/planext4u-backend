# Warehouse and micro-hub fulfillment

Q-commerce is an explicit fulfillment selection. It must not silently replace
standard vendor-managed shipping or promise an unverified ETA.

`inventory.stock` remains the vendor-managed pool. `inventory.facility_stock`
contains disjoint physical stock at a governed WAREHOUSE or MICRO_HUB. A hub has
one immutable warehouse parent in the same tenant/country. Locations require a
canonical district/postal assignment, explicit microdegree coordinates, radius,
review evidence and expiry. Dedicated riders must have an active RIDER identity,
an approved bank-verified rider profile and an operational participant lifecycle.

The governed `SET_FACILITY`, `RECEIVE_FACILITY_STOCK` and
`TRANSFER_FACILITY_STOCK` actions require independent requester/approver identities,
reason and durable replay receipt. Receipt references are unique within tenant,
country and movement kind, so retrying a physical delivery under another change
ID cannot receive the same units twice. Receiving and transfer support at most
100 distinct variants and 1,000,000 units per variant. A transfer subtracts the
source and adds the destination in one transaction; it never adds to global
vendor stock. Every physical change has an immutable ledger delta. A balance
that does not reconcile to the ledger cannot be routed or reserved.

`ResolveRoute(ctx, scope, commercialDecisions, lines)` requires current enforced
PRD vendor/delivery decisions from commercialgeo. It resolves exact published
variant/vendor authority, current district/postal assignment and dedicated rider
jurisdiction. It selects the nearest facility with the entire basket, breaking
distance ties by immutable facility ID. Each facility basket and its stock
ledger use one MVCC snapshot. The displayed distance rounds up; the unrounded
distance enforces the radius. At most 500 active facilities are scanned; larger
unpartitioned cohorts fail closed instead of silently excluding candidates.

Checkout integration must:

1. Add an explicit `Q_COMMERCE` selection and keep STANDARD as the legacy mode.
2. Store the server-generated Route in the quote and immutable authorized terms;
   bind its lines, vendor decisions and selected address to that quote.
3. Call `ValidateInTransaction` inside the READ COMMITTED transaction that inserts
   a new placement authorization. It revalidates the fixed facility and exact
   authority snapshot; it does not switch hubs or reprice when availability moves.
4. Call `inventory.ReserveAtFacility(scope, key, reference, facilityID,
   expectedFacilityRevision, lines, expiry)` before financial effects.
5. Bind the resulting optional `Reservation.FacilityID` to the stored route and
   order/shipment snapshot. Existing Commit, Release, Expire and cumulative Restock
   preserve that original facility; standard reservations still use global stock.

Dispatch integration reads the accepted route from the authoritative order, not
from request JSON. It binds the route to the actual scoped inventory reservation
and shipment, then calls `AuthorizedPickupInTransaction` within the dispatch
authorization transaction. That method rechecks current facility/parent/rider
authority and returns verified facility pickup coordinates. `AuthorizedPickup`
is a separate read-preview wrapper. Actual duty, freshness, capacity, earnings,
offer delivery and task lifecycle remain fulfillment's existing authority.
The dedicated-rider list is an eligible audience, not proof that a rider is
currently on duty or that an offer was delivered. No fake task, ETA or notification
is created by this package.

Lock order is shared `organization:<tenant>`, shared `commercialgeo:<tenant>`,
then shared/exclusive `qcommerce:<tenant>`. Facility governance uses the exclusive
qcommerce lock. Physical reservations and restoration use its shared form plus
canonical stock row locks. Catalog publication and rider-profile mutation
triggers use the exclusive qcommerce lock so revocation cannot race acceptance.
Identity/role/lifecycle changes use the commercialgeo lock. Immutable accepted
orders preserve their original financial terms after later policy changes.

`Workspace` returns at most 500 facilities and 1,000 stock rows with `has_more`
and reconciliation flags. No migration inserts physical stock, enables a mode,
changes a live policy or modifies demo data. Runtime checkout/dispatch and UI
wiring are separate from this module's domain authority.

Validation uses the owned disposable PostgreSQL gate
`TestPostgresQcommerceRoutesPhysicalStockWithoutOversellOrPoolLeakage`, selected
by `QCOMMERCE_DATABASE_TEST_URL`, with `-race -tags=integration`. It exercises
actual restricted admin/commerce/inventory/fulfillment roles, governed receiving
and transfers, duplicate receipts, nearest fully stocked routing, eight competing
holds with one winner, replay/restart, expiry/release/returns to origin, unchanged
vendor stock, stale metadata, source mutation locks, rider/postal/parent revocation,
scope isolation, dispatch pickup, rollback protection and reconciliation failure.

Physical shelf reconciliation uses governed `RECONCILE_FACILITY_STOCK`, with
`CycleCountInput` and `CycleCounts` history in `cycle_counts.go`. An independent
counter and reviewer attest only segregated `UNALLOCATED_SHELF` stock. Reserved
and committed customer custody is excluded. The command requires current stock
and facility revisions, a physical sheet reference, reviewed evidence reference
and an observation within 24 hours after the last stock movement. A stale
observation, duplicate sheet or mismatched existing ledger blocks the whole
command. It cannot repair corrupt books or overwrite reservations. Each signed
quantity difference appends a `COUNT_ADJUSTMENT` journal; a zero-difference
observation still has an immutable count receipt and advances the stock revision.
Later releases and bounded returns restore only their original reserved units.

`TestPostgresQcommerceCycleCountsPreserveCustodyAndRefuseLedgerRepair`, selected
by `QCOMMERCE_CYCLE_COUNT_DATABASE_TEST_URL`, proves real restricted-role counts,
preserved held/committed custody, signed and zero differences, replay/restart,
concurrent compare-and-swap, ledger corruption refusal, scope isolation and
audit-preserving rollback protection in a disposable database.
