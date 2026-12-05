# Current owner visibility and bounded cleanup

The paired social runtime enables the existing narrow identity authority at
startup with `EnableRecipientDiscovery`. Its boolean function denies disabled
identities, completed deletion requests, and scheduled deletion whose deadline
has passed according to the database clock. Logging out, a future deletion
deadline, and a cancelled request do not remove published content. The source
function exposes no contact, session, device, or provider payload.

Posts, feed and profile content, profiles and handle lookup, comment authors,
stories and reels, saved collection contents, and pending follower summaries
apply this owner predicate in SQL before pagination. Saved command receipts are
re-read through current source authority. Private media and avatar resolution
check current ownership before and after the remote signer call. A missing or
unreadable authority is an error rather than an empty or unguarded response.
Historical standalone social-only fixtures remain explicitly unpaired; the
production transaction runtime requires the paired authority at startup.

Call relay cleanup uses the existing SELECT and DELETE ciphertext permissions.
It never requires ciphertext UPDATE or decrypts an expired payload. One
nonblocking transaction advisory lock serializes cleanup workers. Each run
deletes at most its limit of expired ciphertext rows and separately clears at
most its limit of expired call receipts, in the same transaction. A receipt write
failure rolls back both steps. Readiness checks exercise the real reader and
exact cleanup write privileges.

Creator telemetry retention runs even when reward collection is disabled and
enrollment decryption keys are absent. It deletes expired view and interaction
evidence and clears expired encrypted follow/enrollment device context in
bounded scoped transactions. Minimum context for pending or budget-waiting
wallet reconciliation is preserved; it is not a new award authorization and
does not extend its original deadline. Already cleared or preserved enrollment
rows do not crowd actionable scopes out of the cleanup batch.

These changes enforce current reads and the existing retention deadlines. They
do not physically erase an account, revoke previously issued short-lived media
URLs, delete retained private conversation history, remove backups, or implement
a whole-product export or deletion executor. Those remain separate privacy-job
and retention-policy work.

Validation uses disposable databases with the accepted 208 migrations and the
actual `planext4u_social_runtime` role, each pool limited to one connection:

- `SOCIAL_RETENTION_DATABASE_TEST_URL`:
  `TestPostgresSocialRetentionUsesRestrictedImmutableCiphertextAndRunsWithRewardsOff`
- `SOCIAL_OWNER_VISIBILITY_DATABASE_TEST_URL`:
  `TestPostgresSocialOwnerEffectiveDeletionHidesPublishedContentAndPrivateMedia`
