# Qualified telemetry and creator rewards

This module implements the PRD 2.3 interaction thresholds. It does not seed an
award amount, assert a human watched content, infer advertising revenue, or
interpret an accepted follow as a paid subscription. Runtime capability and a
separately approved enabled policy are both required. Missing setup is OFF.

## Policy and governance

`SetRewardPolicy` is `SET_SOCIAL_REWARD_POLICY`.
`ApplyRewardPolicy(ctx, RewardAuthorization, action, policyID, raw)` accepts
strict `CreatorRewardPolicyInput`, optimistic `expected_revision`, distinct
requester/approver identities and an immutable change fingerprint.
`PreviewRewardPolicy(ctx, tenant, country, policyID, raw)` performs read-only
validation against the current revision and immutable rule identities.
`CreatorPolicyWorkspace(ctx, tenant, country)` reads only approved heads and
claim status counts. `CreatorPolicyReady(ctx)` checks actual admin read/write
grants without requiring a media key or wallet connection. An admin-only service
must receive `SetCreatorPolicyLimits` with the actual wallet runtime limits;
missing limits cannot silently permit an unpayable award.

A rule UUID permanently binds source kind, metric, distinct-actor threshold and
points. A changed rule needs a new UUID. Rules for POST/REEL may use qualified
views, likes, comments or shares. CREATOR subscriber rules require the explicit
`subscriber_conversion: ACCEPTED_FOLLOW` setting. No other conversion definition
is supported. Threshold evidence must be from the same published policy revision
and created after the beneficiary's current enrollment. Historical accepted
follows, pending requests, self-interactions and repeated devices cannot become
new conversions by retrying commands.

## Runtime and APIs

Startup installs a stable, rotating 32-byte keyring with `SetCreatorDeviceKeys`,
checks `CreatorRewardsReady`, then enables `EnableCreatorRewards(true)`. The
social owner pool must be independent from its wallet dependency pool. Every
transaction-owned identity, policy, media and content query uses its held query
object. Wallet calls occur after the social lease transaction is released.

Authenticated customer routes use the gateway's trusted tenant, country,
subject, device and exact session headers:

| Method | Route | Response |
| --- | --- | --- |
| POST | `/v1/social/telemetry/views` | `QualifiedViewSession` |
| POST | `/v1/social/telemetry/views/{session_id}/pulses` | `ViewPulseResult` |
| GET | `/v1/social/creator-rewards/eligibility` | `CreatorEligibility` |
| PUT | `/v1/social/creator-rewards/enrollment` | `CreatorEnrollment` |
| GET | `/v1/social/creator-rewards` | bounded `CreatorRewardPage` |
| GET | `/v1/social/telemetry/content/{source_kind}/{source_id}` | owner-only `ContentTelemetry` |
| POST | `/v1/social/ephemeral/{content_id}/interactions` | `EphemeralInteraction` |

Mutations require an idempotency key. Enrollment additionally requires its
reviewed `expected_revision`. Histories omit device/session context, evidence
identities and cryptographic material. Ordinary social actions still work
without analytics consent; they cannot fund a new creator claim in that case.
Enrollment refresh is explicit, and eligibility reports
`ENROLLMENT_REFRESH_REQUIRED` when its retained context needs replacement.

## Evidence and privacy

A qualified view starts only when the client actually displays content. Its
server-issued AEAD token binds scope, exact current session, private device,
source and sequence. The first foreground pulse establishes a baseline. A fresh, fully authorized
source supersedes prior OPEN evidence on that actor/device; it preserves exact
idempotency receipts, original expiries and already QUALIFIED proof. Only
contiguous intervals with previous and current foreground evidence accrue;
video additionally requires previous/current playback and bounded position
advance within the actual processed video duration. Gaps over five seconds,
background transitions and implausible seeks reset the accumulated interval.
The client must not generate synthetic pulses for feed prefetching, a covered
route, a paused player or a background app.

This is bounded first-party telemetry, not device attestation or proof of a
human. Canonical published likes/comments/share intents and accepted follows
are the only other evidence sources. Each metric counts a distinct non-self
actor and a distinct active-session device at most once per content. Session
issuance has per-actor/device concurrency and daily bounds. Actual points credit
also obeys the wallet's cross-account device cap and cooldown.

Every writer and actual credit revalidates active customer role, participant
lifecycle, exact session, analytics consent revision, current publication,
owner, audience, blocks/mutes and sealed media. Images/videos must be actual
ready `visual-v1` outputs; reels additionally require a clean READY social media
job. The original content/media fingerprint remains bound to unpaid claims.
Original private-follow attribution is encrypted and belongs to its requester,
never to the accepting creator's device.

`PurgeCreatorTelemetry(ctx, limit)` bounds retained events, view evidence and
encrypted context. Qualified view evidence survives playback-session expiry
until its configured proof retention horizon. Minimum encrypted recovery
context is retained while a wallet outcome is unresolved; neither its original
authorization nor points expiry is extended. Current revocation immediately
prevents new awards even while an audit/recovery record remains.

## Atomic credits and recovery

`ProcessCreatorRewards(ctx, limit)` leases bounded work and schedules independent
wallet calls. Pending and applied reservations share a serialized creator-day
budget. The wallet locks geography/privacy, audience, policy and creator budget
before account/device locks, then rechecks original authority after all waits.
SQL uses a database-clock fence for first credit authorization.

The immutable actual wallet receipt is validated through the wallet-owner-only
`wallet.social_creator_credit_receipts` projection. The same wallet transaction
marks its social claim and reward event APPLIED. A lost ACK cannot leave a real
credit as an expired or unreserved claim. Recovery still looks up the original
wallet command before rejecting expiry. Dependency errors remain pending and
never become a confirmed zero credit. Receipt mismatches require review and
block subsequent creator claims. Old actor-like/follow rewards remain separate.

Required paired migrations are social11, configuration14, identity13, media8
and wallet10, with contiguous prerequisite owner migrations from onboarding and
recipient discovery. These are prospective, paired releases. After new claims
or credits exist, retain a compatible binary/schema and recover forward;
empty-only SQL rollback tests are not authorization to erase a live ledger.

## Validation

`SOCIAL_CREATOR_DATABASE_TEST_URL` runs seven actual PostgreSQL race gates:

- `TestPostgresCreatorRewardsRequireCanonicalEventsConsentBudgetAndRecovery`
- `TestPostgresCreatorRewardsSerializeDistinctDevicesAndExpiredLostAck`
- `TestPostgresCreatorRewardsAtomicQuotaOutagePrivacyAndLockWait`
- `TestPostgresCreatorMediaPlaybackProspectiveSubscribersAndPolicyAuthority`
- `TestPostgresCreatorPolicyAdminReadinessAndGrantOutage`
- `TestPostgresCreatorAuthorityPrivilegesRetentionAndRollback`
- `TestPostgresCreatorViewSupersessionPreservesReceiptsAndScopedQualifiedProof`

They use distinct restricted social, admin and wallet pools, each capped at one
connection, real wallet appends and actual image/video scan/processing. The
suite covers concurrency, duplicate/restart behavior, expired lost ACKs,
observed account-lock waits, exact quotas, real privilege outages, current
privacy/session/media authority, canonical subscriber attribution, retention
and empty-only down/up dependencies. Unit/race regressions retain existing
social behavior and exercise strict policy validation and token tampering.
