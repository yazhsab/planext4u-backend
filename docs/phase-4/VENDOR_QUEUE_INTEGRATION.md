# Authoritative vendor queue integration

Updated: 2026-11-04. Applies to the durable transaction runtime and vendor app.

`GET /v1/vendor/queue` reads authoritative product orders, food orders and service
bookings. Every source lookup is tenant/country/vendor scoped. The endpoint
requires an approved, verified vendor application and an authenticated vendor
role. It exposes generic customer labels, own totals, immutable owned item names,
variants, quantities, food options/preparation notes, and revisioned allowed
actions; customer identity/contact data, other merchants' product details and
service start codes are excluded.

The default view is active work. `view=history` and `view=all` are explicit
alternatives. Pages contain at most 100 items with a keyset cursor bound to the
vendor and view. The app checks pagination and rejects cycles/duplicates or
more than 500 active records with an actionable operations message; it never
silently drops work. The vendor app has explicit Active/History views. Switching views clears old
rows and rejects late responses from the previous view. History cannot submit
transitions. Pull-to-refresh reloads canonical state.

`POST /v1/vendor/queue/{PRODUCT|FOOD|SERVICE}/{id}/transition` requires
`Idempotency-Key` and a quoted source revision in `If-Match`. Commands go through
the original domain service, not an independently updated queue table. A lost
response can replay with the original revision/key. A changed revision or action
cannot reuse a prior command as a new mutation. Concurrent taps are suppressed
in the mobile controller; conflicts refresh the source queue.

Product vendors accept/reject, pack and mark ready for handover. Restaurants
accept/reject, prepare and mark ready. Vendors cannot mark orders delivered or
customer-confirmed. Multi-merchant products currently expose only the vendor's
own line total and no aggregate mutation actions: shipment splitting remains a
separate Phase 2 task.

Service providers accept/decline, travel, arrive, request a start code, start with
the customer's six-digit OTP and submit completion evidence. Completion captures
and uploads a private SERVICE_COMPLETION image bound to the booking ID. The
backend requires provider ownership, READY state, processor attestation and the
same resource ID. The app reuses an uploaded reference on command retry and can
resume pending processing without retaining raw camera bytes or repeating PUT.
Accepted active appointments expose an immutable customer-owned service-address
snapshot. Requested/declined/terminal queue records omit the destination. Legacy
bookings without a destination cannot advertise travel/start actions. Customer
start codes and contact numbers are never copied into this queue. Final
confirmation and disputes remain customer-owned.

Rejection reasons require 8 characters for Food and 3 for product/service.
Product rejection commits a durable finance intent; a recovery worker restores
stock/points and waits for authoritative refunds. Service decline commits
DECLINE_REQUESTED immediately, releases capacity, blocks accept/start, and
recovers financial compensation without app input before finalizing DECLINED.
Food rejection and timeout also commit a durable compensation intent before
provider work; a leased worker resumes with stable keys and actual refund states.
Neither receipt means refunded. Ambiguous provider POSTs are not repeated.
See VENDOR_REJECTION_COMPENSATION.md, FOOD_COMPENSATION_RECOVERY.md and
SERVICE_COMPLETION_INTEGRATION.md.

The production transaction runtime retires mutable `/v1/vendor/work*` routes with
410 VENDOR_QUEUE_UPGRADE_REQUIRED, so old applications cannot modify independent
work rows while pretending to change customer orders. Deploy the updated vendor
app with this runtime. Legacy in-memory fixtures retain their isolated test/dev
behavior. Dashboard open-work counts and completed sales derive from canonical
source records instead of legacy work_items.

Historical legacy work rows are not converted into customer transitions, booking
proof, or refunds. Reconcile historical state explicitly; do not infer money or
evidence from a legacy status. New migrations are additive and test-only database
runs use isolated disposable PostgreSQL instances. No live refund, deployment or production
schema migration is part of local verification.

Evidence includes backend ownership/replay/HTTP tests, real PostgreSQL queue and
canonical lifecycle tests, booking/private-media denial and recovery tests,
rejection restart/finance tests, mobile API/controller/widget tests, and 200%
text-scale queue coverage. Native/device/provider acceptance remains a release
gate; source tests do not replace it.
