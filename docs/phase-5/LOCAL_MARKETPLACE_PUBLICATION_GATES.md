# Local marketplace publication gates

Updated: 2026-11-04.

Home publication re-reads the tenant/country/owner verification record inside the
publication transaction and locks it through commit. Missing, revoked or expired evidence
denies publication even when the draft's `kyc_verified` snapshot is true. A draft
created before verification can publish after the authority records verification.
The client cannot supply or override verification status. Hosted provider attestation and its validity are implemented by the owner
identity authority; historical verification without a deadline is not current.

Classified expiry is enforced directly during browse, detail reads, and contact
disclosure. The retention worker is cleanup, rather than the access boundary.
At the exact expiry instant, buyers cannot fetch the listing or reveal its
contact; owners see an expired projection and can repost an ordinary expired
publication. Neither `PENDING_REVIEW` nor `REMOVED` can be reposted, even after
its previous publication deadline. Moderation restoration also rejects expired
records; review cannot silently extend the seller's publication lifetime.

Local race tests and isolated PostgreSQL acceptance tests cover revoked/missing
verification, verification after draft creation, exact expiry before retention,
owner expiry state, moderation bypass denial, normal repost, and the admin
restore expiry gate. Contact remains encrypted in the database and is disclosed
only after customer consent and matching tenant/country checks.

Owner recovery, persisted actual-party inquiry/visit workflows, safe owner edits
and withdrawal, hosted owner-verification ingestion, processed private home/ad
images and paid entitlement-backed listing plans are implemented. Provider-backed
market estimates use actual property facts and return unavailable when no current
sufficient evidence exists. They never derive a market value from asking price.
See MARKETPLACE_OWNER_WORKFLOWS.md, HOSTED_OWNER_IDENTITY_AUTHORITY.md,
PRIVATE_LISTING_IMAGES.md and HOSTED_LISTING_PLANS_AND_MARKET_ESTIMATES.md for
protocols, migration cutover and environment-specific release evidence.

Privacy-preserving nearby discovery and explicit phone/WhatsApp handoff are
implemented. See PRIVATE_HOME_DISCOVERY_AND_CONTACT_HANDOFF.md for the public
coarse-grid contract and migration8. Map sharing uses approximate public areas;
private owner coordinates are never exposed through radius search or map URLs.
