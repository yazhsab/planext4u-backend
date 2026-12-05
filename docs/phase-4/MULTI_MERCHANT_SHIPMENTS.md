# Merchant shipments and independent returns

Updated: 2026-11-04.

New product orders containing more than one merchant create one deterministic
shipment per merchant in the same transaction as the customer order. Each owns
its immutable lines, commercial allocation, revision, timeline and proof. Single
merchant orders keep their existing aggregate lifecycle. The vendor queue keeps
the parent order ID in its path and returns `shipment_id`; a command supplying an
unrelated shipment ID is rejected. Merchant commands update only that shipment.
The normalized queue reads its own shipment status, including Active/History,
instead of using a sibling merchant's parent status.

Aggregate fulfillment follows the least advanced non-rejected parcel. One POD
never means every parcel was delivered. Completed requires each active parcel's
customer confirmation. `POST /v1/orders/{order_id}/shipments/{shipment_id}/confirm`
requires customer scope, an empty JSON object, the quoted shipment revision and
an idempotency key. Whole-order vendor/rider overrides are rejected for mixed
orders. Customer cancellation is limited to orders whose parcels are all still
cancellable and have no merchant rejection; parcel tracking and rider contact
must identify the particular shipment.

Shipment `total` is gross before points. Allocated `amount_due` values sum to the
parent's cash total; `wallet_applied` values sum to its points value. Discounted
product charges stay with their immutable lines. Platform fee, fee tax and
delivery fee are split using deterministic integer remainders, without floating
point or overflowing multiplication. Merchant commission is preserved separately.

New wallet allocation is `per-unit-v1`. The quote caps whole points before any
money effect using every line's commercial limit and the minimum refundable
unit charge. Purchased lines retain their whole-point allocation and historical
point value. Fees do not receive points. This avoids requesting an external refund
against money that was never paid: two items costing 150 minor units each, with
points worth 100, can use at most two points and 100 cash. Each separate return
then restores one point plus 50 cash. Today's point policy cannot change that
credit. Odd discounts/taxes use cumulative quantity differences so repeated
partial returns cannot over-refund rounding remainders; inclusive tax is never
charged again during refund calculation.

Merchant rejection atomically records a shipment-specific compensation intent.
It never creates a whole-order refund intent, even when every merchant rejects.
The finance worker restores only owned stock and points and settles the allocated
cash obligation through the payment authority. `refund_state=PENDING` remains
until authority completes it. A cancelled uncollected COD allocation is not
labelled refunded. See the paired COD and compensation integration guides for
their authority boundaries.

Mixed-order returns use independent cases. `return` remains the latest case for
compatibility; `returns` contains all cases including that latest case. A case
does not overwrite parent fulfillment state, and a sibling parcel can progress
while inspection/refund is pending. Only delivered/completed, non-rejected units
are eligible. Earlier non-rejected cases reserve their quantities. One active
case is allowed at a time; refunded and rejected history remains immutable in
future responses. An old command replays its original result without changing a
new case. New approval and an ordering-owned recovery intent commit atomically;
the leased worker resumes restock, wallet and provider operations after restart.
Recovery acknowledgement is denied until that exact case is actually refunded.

Ordering migrations 4 and 5 add shipment and return recovery projections. They
do not issue historical refunds, recreate past POD or infer a wallet conversion
rate. Safe unfulfilled legacy mixed orders can materialize metadata; unknown
historical wallet allocations and advanced legacy states remain for reconciliation.
Downgrade refuses to discard shipment proof or finance/recovery audit rows,
including completed records. Preserve those records before planning a downgrade.

Local unit/race and isolated PostgreSQL tests cover independent concurrent
merchant revisions, exact replay, tenant/customer/merchant isolation, own queue
history, per-parcel POD and confirmation, rejection lease recovery, return
history and quantity caps, approval recovery, sequential partial returns and
minor-unit/whole-point conservation. All providers and identities in these tests
are synthetic. Native device, provider acceptance and production rollback
rehearsal remain separate release evidence.
