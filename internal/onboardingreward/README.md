# Registration and onboarding rewards

This module implements PRD §2.3 with explicit approved point amounts and expiry. There are no default welcome/referral awards. An active dual-approved policy must exist for the tenant and first registration country. The PRD supplies no point amounts, so synthetic acceptance-test values are never production configuration.

Registration means a server-created CUSTOMER identity with an authenticated scoped session and acceptance of the current published required Terms of Service and Privacy Policy. The system has no app-store download attestation and does not claim one. Onboarding additionally requires a completed display name, locale and timezone. GPS, advertising, analytics and marketing permissions are optional and never determine eligibility. A referral code must have been applied before the onboarding authorization is frozen; later applications cannot rewrite an already completed event.

The first policy establishes an immutable enrollment cutoff using the database publication clock after authority locks settle. An explicitly requested cutoff cannot precede that fresh database time. New session, mandatory-consent and referral-attribution event timestamps use the same database clock; the requested positive session lifetime is preserved. A new identity's actual first session records a database-observed enrollment instant, separately from its original creation timestamp, so an old account's later login cannot re-enroll it. Existing identity and reward history is not rewritten. Later policies retain the cutoff, including disabled versions. Old identities retain legacy first-purchase referral behavior; enrolled identities never fall back when the new policy is disabled.

## Runtime wiring

* Construct `WalletAuthority(Keys)` with a stable 32-byte private device key and a retained keyring of 32-byte signing keys (current key plus pending historical keys).
* Construct `wallet.NewOnboardingService(walletRuntimePool, clock, authority)` with its own bounded wallet credential pool. Do not grant wallet mutations to identity runtime.
* Construct `NewService(identityRuntimePool, clock, walletService, keys)` and require `Ready(ctx)` before enabling the feature.
* Construct a read-only `NewPolicyService(identityRuntimePool, clock)` for `identity.SetRequiredConsentValidator(policy.ValidateRequiredConsent)`. The governed admin policy service uses the separate admin pool.
* Install `identity.SetRewardObserver(func(ctx, trusted, onboarding) {...})`: call `Register`, then `CompleteOnboarding` when onboarding=true. Identity runs this only after committed successful authentication, profile or mandatory consent operations. Reward failures cannot turn committed identity operations into failed identity requests. Use a bounded callback context and safe diagnostic logging without private source payloads.
* Install `points.SetRegistrationReferralGuard(ReferralGuard())` on every production points-wallet instance that accepts/activates referral applications. This is required to prevent old first-purchase activation for enrolled registrations.
* Register `NewHandler(service)` routes behind the existing authenticated gateway. POST `/v1/me/registration-rewards`, POST `/v1/me/onboarding-rewards`, and GET `/v1/me/onboarding-rewards`. POST accepts an absent body or an empty JSON object only. No amounts, device data, peer identity, success flag or completion facts are accepted.
* Run bounded `RunOnce(ctx, limit)` periodically for durable pending authorizations (1–100). It does not discover or invent events. Requests can refresh existing authorized events explicitly. Never remove pending authorizations, original keys or receipts to retry a financial effect.

Policy administration uses `NewPolicyService(adminPool, clock)`, `Apply(ctx, Authorization, PublishPolicy, targetID, JSON PolicyInput)` and `Workspace(ctx, tenant, country)`. Authorization must originate from the governed two-person fresh-MFA admin executor; arbitrary public callers cannot supply approval authority. The service also enforces different requester/approver identities, scope, revision, immutable versions and exact command replay.

## Durable credit protocol

An immutable signed identity completion is committed before wallet effects. The wallet independently reads the exact source, current required consent and active policy, scoped authenticated session, first-registration device proof, referral ownership, active identities and deletion state inside its transaction. Welcome and both referral credits, original-expiry lots, claims, legacy-dedup guard and batch receipt commit atomically. There are no provider calls or cross-pool reborrows inside this transaction.

Recovery first reads an independently verified actual wallet batch and every actual ledger credit, before consulting current policy or signing keys. It never treats a caller acknowledgement as financial truth. A committed lost acknowledgement therefore cannot duplicate credits. Original authorized policy amounts and expiry remain unchanged across restart or policy replacement. If recovery occurs after original expiry, credit and immediate expiry are recorded; recovery never renews spendable points. Already paid history survives policy disable.

The common advisory lock order is commercialgeo tenant shared (exclusive for source/policy mutation), registration-reward tenant exclusive, referral/claim guards, then sorted wallet accounts. This serializes source revocation, referral attribution and per-device budgets. Identity credentials, raw device IDs and refresh tokens stay private. Public status contains only the caller's own outcome and point/expiry amounts.

## Additive migration cohort and validation

Required owner-local pairs: identity 000012, configuration 000013, wallet 000009. Standalone acceptance uses frozen194 plus only these pairs =197. It excludes held telemetry/ads/vendor-read migrations. Do not run an unfiltered migration directory to accidentally activate unrelated staged work. Posted rewards require roll-forward recovery; down migrations refuse to erase paid histories.

Actual isolated restricted-role PostgreSQL/race gates use `ONBOARDING_REWARD_DATABASE_TEST_URL` and `P4U_MIGRATIONS_TEST_ROOT`:

* `TestPostgresRegistrationOnboardingUsesServerFactsAndAtomicScopedRewards`
* `TestPostgresRegistrationRewardLostAcknowledgementRestartAndImmutablePolicy`
* `TestPostgresRegistrationRewardRevalidatesConsentPrivacyAndPrivateSource`
* `TestPostgresRegistrationRewardAutomaticObserverAndSharedDeviceConcurrency`
* `TestPostgresRegistrationRewardPolicyIsGovernedDisabledByDefaultAndCannotBackdateEnrollment`
* `TestPostgresMessagingBooleanAuthorityDoesNotGrantPrivateIdentityData`

Referral-code allocation has a separate actual restricted-role collision/concurrency/legacy replay gate in wallet: `TestPostgresReferralCodesRemainOwnedAcrossCollisionConcurrencyAndLegacyReplay` with `REFERRAL_CODE_DATABASE_TEST_URL`. Existing legacy owned codes and activated claims are preserved; new codes use persisted cryptographic random allocation and unique-conflict retries.

No migration, reward, account or provider effect is applied to a live deployment by these tests. External sign-in provider verification is represented only by a bounded synthetic test verifier; this is not proof of a production provider configuration.
