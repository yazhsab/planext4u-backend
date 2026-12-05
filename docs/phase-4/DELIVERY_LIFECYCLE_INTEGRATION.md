# Durable rider/customer delivery integration

Updated: 2026-11-03. Source acceptance; deployment acceptance remains separate.

## Runtime behavior

The transaction runtime installs `deliverysync.Service` as the production dispatch
source authority. Creating a task requires an existing PRODUCT or FOOD order
ready for handover, the actual customer and vendor/restaurant owner, matching
currency, and the source delivery postal zone. Source lookup failures fail closed; temporary source outages return a retryable
503 rather than claiming a permission failure. Product dispatch currently
requires a single merchant per order. Multi-merchant shipment splitting and
per-shipment customer chat/tracking remain separate integration work.
Service visits continue through the booking start-OTP/completion evidence flow;
they cannot be represented as parcel delivery tasks by this adapter. Routes,
addresses, distance and rider pay still come from the authorized dispatch workflow;
this bridge does not invent routing coordinates or a compensation policy.

Assignment, pickup (including offline pickup), and verified delivery each insert
an ordered event in the same PostgreSQL transaction as the rider task. An outbox
failure rolls back the task mutation and its idempotency record. Events contain
opaque identities, lifecycle status and verified private evidence IDs. They contain
no OTP, GPS coordinates, address, image bytes or recipient name.

A separate bounded-batch worker leases the oldest pending revision per task. Other
tasks can progress while a failing task retries. Leases expire after crashes.
Failures back off up to 256 seconds and remain pending until the source can accept
them. Applying an event and acknowledging it use separate commits, so the sink
checks authoritative state and skips already-applied transitions. Source order
revisions, history and settlements do not duplicate after replay.

PRODUCT progresses through assigned, picked up, out for delivery, and delivered
pending customer confirmation. Customer confirmation, returns and refunds remain
owned by the existing order lifecycle. FOOD progresses through rider assigned,
picked up and delivered. Arbitrary RIDER principals cannot directly use the food
dispatch transition endpoint; their assigned task and its evidence authorize the
integration. Operators retain their existing dispatch recovery capability.

## Location and conversation privacy

Customer/restaurant tracking requires their own active assigned or picked-up
delivery. Participant identities are the original customer/merchant stored at
conversation creation, not any subsequently appended rider. Tracking ends at
delivery. Unrelated users and role-swapped parties receive no rider location.
Reassignment removes prior riders from chat participants. Conversation updates
include tenant and country in addition to order ID.

## Scoped offline recovery migration

Fulfillment migration 6 adds scoped location/recovery tables without deleting the
legacy tables. Runtime reads, sequence counters, replay lookups, writes and command
locks include tenant, country and rider. Replays compare a digest of the complete
command. The same command ID with altered content is rejected.

Before migrating an existing environment, drain old runtime writers and pause
rider traffic for the cutover. The migration copies the existing records and
refuses to guess an offline record's scope if its rider has zero/multiple profile
scopes. Reconcile those historical records before retrying. Old command records
without a fingerprint cannot be replayed as newly trusted commands; clients must
refresh affected jobs and discard/reconcile those legacy queued commands.

Rollback refuses to discard new scoped location/recovery state. It must be
reconciled before reverting the schema/runtime. Do not run old and new recovery
writers simultaneously. Legacy tables remain intact for comparison and a later,
reviewed contraction migration.

Migration 7 adds the delivery outbox. Drain its pending events before rollback;
the down migration refuses otherwise. Existing delivered/assigned tasks are not
automatically replayed into customer orders: reconcile historical lifecycle gaps
before activation to avoid manufacturing customer delivery evidence.

## Operational checks

Monitor pending count, oldest pending age and attempts; alert on age exceeding the
agreed delivery tracking SLO. The worker emits generic pending/progress diagnostics
without customer identifiers or provider error text. Example diagnostic query:

```sql
SELECT count(*) AS pending,
       min(created_at) AS oldest_pending_at,
       max(attempts) AS highest_attempt_count
FROM fulfillment.delivery_sync_outbox
WHERE completed_at IS NULL;
```

When an event cannot converge, inspect the scoped task and source order using
approved operations access. Restore the valid source lifecycle or correct the
underlying database/provider failure; pending events retry automatically. Never
mark a source delivered or an event complete simply to clear a backlog.

## Executable evidence

- `go test ./internal/deliverysync ./internal/fulfillment ./internal/food`
- With isolated database URLs: integration suites for migrations, fulfillment,
  food, and deliverysync.
- PostgreSQL tests cover source-order → rider → customer POD, process restart,
  apply-before-ack crash replay, atomic outbox rollback, ordered retry, one earning,
  active-party tracking, reassignment chat revocation, tenant/country replay
  isolation, altered-command rejection, legacy backfill and unsafe rollback refusal.
- `make verify`: contracts, migrations, vet, unit tests, race tests and builds.

Device staging tests, routing-provider acceptance, live operational alerts,
historical reconciliation and production rollout remain release evidence.
