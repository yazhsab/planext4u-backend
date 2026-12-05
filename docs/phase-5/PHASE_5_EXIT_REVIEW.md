# Phase 5 backend exit review

## Decision

Phase 5 implementation is complete. Engagement, local verticals, emergency and
governance are additive greenfield services behind the authenticated gateway;
no Lovable/Vercel source is used.

## Delivered scope

- Socio private/public profiles, follow requests, block/mute precedence,
  deterministic ranked feed, posts, product stickers, reactions, collections,
  nested comments, mentions, hashtags, reports and appeals.
- Quarantined/scanned media, manual four-eyes moderation, stories, highlights,
  reels, expiry/purge, DMs, requests, voice-note references, presence TTL and
  authorized WebRTC signalling.
- Homes owner KYC, drafts/publication, search/geo metadata, amenities, versioned
  estimates, inquiries, visits, plans and featured entitlements.
- Classified posting/moderation, masked contact, explicit WhatsApp/phone
  consent, reports, expiry/repost and featured entitlements.
- Emergency consent, atomic responder assignment, expiring live location,
  requester/responder communications, state transitions, escalation and
  aggregate-only SLA reporting.
- Country-scoped governance dashboards, finance/operations reports, maps,
  heatmaps, leaderboards and intelligence projections, plus controlled content,
  policy, country, emergency and intelligence operations.
- Authenticated, redacted account data export and auditable deletion scheduling
  with a 30-day recovery period.

## Safety and production controls

Tenant and country checks are enforced in every domain. Sensitive projections
are masked; precise emergency location is TTL-bound and revocable. Privileged
operations require a fresh MFA session, capability authorization, immutable
audit evidence and independent approval. Commands are idempotent and revisioned
where concurrent changes can conflict. PostgreSQL ownership boundaries and
forward/from-zero migration checks cover every new service schema.

## Acceptance evidence

| Gate | Evidence |
| --- | --- |
| Contracts | OpenAPI compatibility baselines, sensitive-field markers and generated fixtures pass `make contract-check` |
| Database | Social, local-vertical and emergency schemas pass migration catalogue/from-zero checks |
| Domain | `BE-P5-002` through `BE-P5-011` unit and HTTP suites cover privacy, moderation, ownership, consent, assignment, masking and RBAC |
| Integrated journey | `TestBEP5012CompletePhase5GatewayJourney` crosses media moderation, messaging, Homes, classifieds, emergency and governance |
| Performance | `TestBEP5012EngagementAndLocalVerticalReadLoadMeetsLatencyBudget` runs 320 concurrent controlled reads with a 400 ms p95 budget |
| Concurrency | Go race tests plus atomic assignment, idempotency and revision-conflict suites pass |
| Administrator UI | TypeScript, ESLint, Vitest coverage, production build, Playwright responsive and accessibility gates pass |
| Full source | `make verify` passes formatting, contract, migration, vet, unit, race and build gates |

## Emergency retry privacy

Emergency commands retain their key, fingerprint and resource ID. An exact
retry of a request or message uses the current resource and checks the
actor's current scope, role and assignment. Request replay applies the same
consent, capture time and location freshness checks as an ordinary read.
Resolving a request clears location consent, ciphertext and capture time.
The database rejects attempts to reopen a resolved location.

Emergency migration 4 converts the earlier response snapshots to UUID
references while keeping every command fingerprint. It clears the legacy
JSON field and constrains it to an empty object. A bad legacy ID aborts the
upgrade. Deploy the migration and reference-aware Transaction binary together.
The previous binary can be restored with the down migration only while the
retry ledger is empty. Earlier backups and WAL remain subject to the storage
retention policy.

Run `make test-emergency-integration` with a local PostgreSQL service to verify
the replay, role and MFA boundaries, expiry, revocation and upgrade behavior
in independently created databases. The application test checks that a
resolved request stays resolved and a deleted resource does not reappear
through a retry.

## Deployment gates

Production activation remains intentionally configuration-controlled. Legal
approval for emergency operations, regional responder SOPs, real provider
credentials, production data migration rehearsal, external penetration testing
and environment-scale soak evidence must be attached to a release. These are
release approvals, not missing Phase 5 source implementation.
