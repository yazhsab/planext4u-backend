# Personal classified discovery and dedicated listing forms

The client walkthrough release supports personal classified listings with exact registered neighborhood, city, district, state, zone and national filters, plus dedicated Jobs and Matrimony posting and discovery. This is not completion of vendor advertising reach. Business listings remain withheld from discovery and new business publication is rejected while vendor discovery is disabled.

## Requirements and delivered behavior

PRD section 2.4 names Job Portals, Matrimony, Real Estate, Furniture and Used Goods and requires the listing index to filter strictly within the selected registered boundary. The implementation uses canonical country/state/city nodes and independently governed district/neighborhood areas. District assignment is explicit; locality text never implies ancestry. Deactivated areas, foreign identifiers and stale district assignments fail closed. Legacy ads remain in the owner workspace and must be registered before entering the new geographic index.

Jobs provide employer, employment type, work arrangement, experience, skills and an optional exact salary range with an explicit pay period. Search salary comparisons require that period. These structured fields are implementation choices that make the named category usable; the release does not claim recruitment pipelines or CV screening.

Matrimony provides an adult profile, display name, optional education/occupation and explicit publisher permission to publish. Ages below 18 and profiles without affirmative permission are rejected. Contact remains encrypted and masked and requires separate disclosure consent. The release does not claim automated matchmaking.

Owner correction, withdrawal, expiry, reports, moderation, owned processed media and authenticated paid-plan workflows continue through the existing secured listing lifecycle. A newly submitted ad is never optimistically inserted into a different selected boundary. Late responses and read failures cannot repopulate a stale location with broader results.

## Explicit remaining scope

PRD section 1.2 also applies eight vendor reach tiers to Classifieds. That discovery integration is **not enabled in this release**. A server-derived vendor classification considers durable vendor onboarding and actual current identity roles, so a vendor cannot use a cached CUSTOMER-only session claim to enter the personal index. Existing business classification never becomes a personal reach bypass. Registered business accounts are withheld rather than assigned an invented tier, distance or location.

Current checkout/placement reach enforcement is separate from catalog and service discovery exposure. Those discovery paths still need their own final requirement review before the complete cross-module visibility rule can be marked finished.

## Minimal paired rollout

Start from the released 188-migration cohort and add only:

- `local_verticals/000009_classified_registered_geography_profiles`
- `supply/000006_classified_vendor_visibility_reader`
- `identity/000011_classified_subject_visibility_reader`

Identity 11 was an unapplied slot swap with the held telemetry projection, now identity 12. Applied identity migrations through 10 were not changed. Social configuration 13, Ads configuration 14, future visibility reader configuration 15 and commerce reader 12 are not dependencies of this personal release.

Call `PostgresService.EnableClassifiedGeography()` in production composition and run its normal `Ready` check or `ClassifiedGeographyReady`. Keep `EnableClassifiedVendorDiscovery()` unused. The legacy constructor remains compatible with the previous schema. Enable geographic publication only with the paired mobile version and actual canonical geography data; do not infer geography or backfill business proof from old locality strings.

The mobile picker needs governed HQ → COUNTRY → STATE → CITY nodes. A district belongs to a state; a neighborhood belongs to a city. The independently approved city/district assignment establishes district membership. No synthetic vendor reach, financial terms or payable evidence is required for this walkthrough.

## Validation evidence

`TestPostgresClassifiedRegisteredBoundariesJobsMatrimonyAndPrivateLifecycle`, using `CLASSIFIED_LISTING_DATABASE_TEST_URL`, passed with the exact minimal 191-migration cohort under restricted runtime roles and the race detector. It checks all six boundaries, misleading identical locality strings, real active publisher identities, Jobs/Matrimony rules, private contact consent, scoped edits, withdrawal, restart, current reparenting/deactivation, business claim bypass prevention and disabled publisher removal. `P4U_MIGRATIONS_TEST_ROOT` selects the paired migration set.

The independent area registry PostgreSQL gate covers governance replay, current revisions, country/tenant isolation, scoped pagination, deactivation and migration rollback/upgrade. The previous eight-migration marketplace integration gate also passes with the new source and the feature disabled.

Nine focused mobile tests cover actual canonical posting pickers, full Jobs/Matrimony submissions, explicit adult consent, exact money, scope-aware API pagination, option cursor recovery and stale/outage handling. The affected marketplace/media/contact regression suite passed 51 tests, and the final classified/media subset passed 21 tests with zero static-analysis diagnostics. These are local source-validation results; production provider configuration and complete vendor discovery are not represented as finished.
