# Audience segmentation

PRD §3.4 requires explicit static lists and automatically refreshed dynamic
groups. Audience membership is descriptive segmentation data; a group named
“Superapprover”, a participant job role or a reporting position never grants
administrative authority. Production mutations execute through the live
Program Setup permission matrix and independent fresh-MFA approval workflow.

`NewService(pool, clock)` exposes `Apply`, paginated `List`/`Members`, `Workspace`,
`Ready`, and the scheduled `RunOnce` worker. Configuration migration 000008 owns
the group definitions, current membership, immutable membership-difference/run
audit and immutable governed-command receipts. Participant and organization
authority remain in their owning domains and are read through narrow grants.

Static replacement accepts at most 1,000 unique existing enrolled participant
references in the same tenant/country. Disabled identities, unknown identities
and mixed-scope batches reject the whole replacement. REGISTERED/REJECTED
participants may appear in explicit review lists. An empty explicit list clears
the group; omission is invalid. Additions/removals, new generation and replay
receipt commit together. Current disabled identities are also excluded from reads
immediately, without waiting for a manual list replacement.

Dynamic criteria use AND between dimensions and OR within selected roles or
statuses. Job criteria match any assigned role or only the primary job role.
Geographic subtrees follow canonical HQ/country/state/city parent links;
reporting subtrees follow the separate canonical reporting tree. Hierarchy
criteria require an active dated reporting membership and can require its
primary organization flag. If both hierarchy criteria are present, the same
membership must satisfy both. Geography is the reporting position's geographic
anchor, never an inferred device location. Recursion and every join repeat
tenant/country scope, including shared-HQ boundaries.

Custom attributes use exact string equality. Performance metrics use bounded
nonnegative integer minimums/maximums; a missing metric does not match. Tenure is
the floor of elapsed account-age days from canonical identity creation time;
minimum and maximum are inclusive, up to 36,500 days. Future-created and currently
disabled identities never match. An empty implicit “all users” rule is rejected;
operators can explicitly select all three statuses when that is intended.

The refresh interval is an implementation choice of 60–86,400 seconds, satisfying
the PRD's scheduled automatic refresh without introducing an unevaluated cron
expression language. `next_run_at` and complete membership generations are
durable. A worker locks one due row with SKIP LOCKED and evaluates all participant
criteria in one coherent source query, bounded at 50,000 members. Differences and
the full replacement commit in the same transaction. Concurrent workers cannot
publish duplicate generations; process failure before commit leaves the old
complete generation and due schedule for recovery. A failed source evaluation
records a bounded error and durable one-minute retry backoff. It never publishes
an empty segment as a successful result. Reads fail closed while a refresh has
failed, or while an edited rule awaits its first successful generation.

Deactivation hides the group and stops scheduled refresh while retaining its
history. Updating a static name preserves its approved membership. Updating a
dynamic rule invalidates the previous generation until recomputation. Explicit
governed recomputation and the scheduler use the same evaluator/replacement
logic. Canonical geography moves, ended reporting memberships, status changes,
metric/attribute changes and disabled accounts are removed on the next scheduled
generation. Downstream notification dispatch still checks current operational
eligibility, preferences and consent independently; audience membership alone
never authorizes sending a message.

The admin page exposes typed metadata and criteria fields, checked job/status
options, numeric thresholds/tenure, scoped static batches, group/member paging,
refresh state, and independent approval. It does not ask operators to edit JSON.
Disabled, failed and not-yet-refreshed groups cannot expose a stale member list.
Source-side decisions and revision checks remain authoritative.

The restricted-role PostgreSQL/race gate
`TestPostgresAudienceStaticValidationDynamicCriteriaScheduleRecoveryAndRemoval`
uses `AUDIENCES_DATABASE_TEST_URL`. It covers atomic batch rejection, replay and
concurrent retries, current-scope pagination, all combined dynamic criteria,
eight concurrent workers, a new worker process resuming persisted due work,
canonical geography reparent/removal, ended membership removal, actual revoked
source SELECT authority and recovery, append-only audit and migration rollback/
upgrade. It additionally executes a real governed audience command through live
admin policy, rejecting stale MFA, Viewer mutation and requester self-approval.
Ten focused UI tests cover typed requests, exact revisions, empty replacement,
safe thresholds, pending/failed refresh, permission/MFA controls and pagination.
