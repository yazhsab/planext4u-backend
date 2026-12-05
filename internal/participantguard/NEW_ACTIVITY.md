# Prospective activity admission

Identity migration16 adds only
`identity.participant_can_start_activity(tenant,country,subject)`: a boolean
SECURITY DEFINER function with a pinned search path and explicit execute grants.
It composes current operational enrollment with active identity and database-clock
scheduled/completed deletion denial. Missing/disabled identities, due scheduled
requests and any completed request deny; future and cancelled requests preserve
normal eligibility. No contact, provider, device or session table is granted.

`PARTICIPANT_NEW_ACTIVITY_ENABLED=true` is an explicit trusted transaction-runtime
startup selection after the paired migration. Every configured owner verifies
actual execution authority; missing schema/grants fail startup/readiness and
requests rather than falling back. DefaultOFF preserves lower208 schema behavior.
This switch is not a client payload or administrative role permission.

Prospective checks cover durable catalog quote creation and first placement
intent (including legacy financial policy), Food/Booking first authorization and
reviewed quote callbacks, current commercial geography authorizations, new Q
rider selection/dispatch audience, and new rider offer acceptance. First durable
purchase intents recheck after other authority waits. Offer acceptance uses read
committed, locks organization then commercial geography before row locks, and
checks the current boolean again in the assignment UPDATE after waits. The
signature/UUID parameter binding remains exact. Readiness uses the owner pool
outside source transactions; admission queries use the held transaction.

The old `participant_is_operational` function, historical payment/source/payout
eligibility and original purchased snapshots are unchanged. Existing durable
intent and accepted-offer replays preserve their original receipt. Accepted task
completion, earned ledger evidence and payout source validation do not use this
new admission function. This is no erasure worker and is not a decision to revoke
previously earned money, issue refunds, or abandon already purchased fulfillment.

The isolated209 gate cohort is accepted208 plus only the new identity16 pair.
Tests use actual restricted source roles with MaxConns1: new activity boolean,
current-clock/actual lock waits, legacy208 OFF vs explicit enable failure,
Food/Booking denial before effects with original-intent replay, catalog quote and
purchase/Q route denial, and rider assignment denial after a task-row wait.
