# Commercial geographic eligibility

`prd-finance-v1` requires independent, current geographic authority before a new
checkout placement can be authorized. Other purchased policy versions keep
their existing behavior. No migration populates or enables a commercial policy,
vendor, customer address or demo location.

| Vendor tier | Eligibility |
| --- | --- |
| LOCAL_BASIC | Great circle distance at most 2,000 m |
| LOCAL_STANDARD | At most 5,000 m |
| LOCAL_PREMIUM | At most 10,000 m |
| PAN_INDIA_BRONZE | Same active independently registered DISTRICT, via explicit current city-to-district assignments |
| PAN_INDIA_SILVER | Same STATE node |
| PAN_INDIA_GOLD | Same explicit NORTH/EAST/WEST/SOUTH state zone |
| PAN_INDIA_PLATINUM | Destination state in the vendor's explicit set of at least two states, including its origin state |
| PAN_INDIA_DIAMOND | Same canonical COUNTRY node |

Local distances use the IUGG mean Earth radius of 6,371,008.8 m, compare the
unrounded haversine result with the radius and round up only the displayed metre
value. Crossing the antimeridian is supported. Country scope always applies,
including to local vendors near an international border. Bronze can serve two
different cities in the same district. A shared state, city name or missing
district mapping never implies a district match. District and assignment
revisions are bound to new quote fingerprints; deactivation, reassignment or a
city moved outside the district's registered state fails closed. Historical
authorized order JSON remains unchanged. Empty zones and missing
state assignments never imply national eligibility.

Governed actions `SET_VENDOR_REACH`, `REVOKE_VENDOR_REACH`,
`ATTEST_DELIVERY_LOCATION` and `REVOKE_DELIVERY_LOCATION` require distinct trusted
requester/approver identities, a reason, revision comparison and a durable replay
receipt. Each replacement preserves the prior immutable snapshot. These actions
belong behind the server's administrative governance boundary; customer request
payloads must never construct `Authorization`.

An approved vendor application and current VENDOR identity role are required for
vendor reach. The vendor's attestation binds that application revision, its
origin district and explicitly supplied integral microdegree coordinates. An
address attestation requires a current CUSTOMER identity, active serviceable
owned address, matching canonical district postal assignment, independent
coordinates, evidence reference and expiry. Both coordinate components must be
explicit, including a valid zero. No raw customer coordinate or legacy vendor
service-zone radius is treated as verified geocoding. An evidence reference is
an administrative review record identifier; this module does not claim to call
an external geocoder or verify geographical polygons.

Quote calls `Resolve`. Its `Decision` includes the exact tier, source revisions,
current ancestry/zone revisions, state assignments, coordinates, evidence expiry
and fingerprint. A changed address content hash fails closed even if an old
writer forgot to increment its revision. The commercial price tier must equal
the vendor's approved geographic tier; a product price override cannot broaden
the vendor's reach.

Placement calls `ValidateInTransaction` **inside the READ COMMITTED transaction
that inserts the new durable placement authorization**, before money, stock or
provider effects. The checkout adapter must require a decision for every PRD
vendor line, bind its vendor/address/tier/policy to those quote lines and preserve
the decision in immutable authorized terms. This module cannot discover a
decision removed from a caller's array. Empty arrays support legacy checkouts.
`Revalidate` is a read-preview convenience, not an atomic placement boundary.

The authorization transaction acquires shared `organization:<tenant>` followed
by `commercialgeo:<tenant>` advisory locks. Organization mutation uses the
exclusive organization lock; commercial geography mutation takes the shared
organization lock followed by the exclusive commercialgeo lock. Owner-local
address, vendor application, identity and role mutation triggers take the
exclusive commercialgeo lock. Thus edits/revocations wait until authorization
commits, or a new authorization observes their committed result. The immutable
authorized order is not repriced when an address, tier or geography later
changes. Historical parent reconstruction is outside this module.

`Workspace` returns at most 500 vendor and 500 delivery attestations with
`has_more`; inactive and expired records remain visible for audit. `active`
describes the attestation, not a substitute for a current eligibility decision.

Validation:

```
go test -race ./internal/commercialgeo
go vet ./internal/commercialgeo
COMMERCIAL_GEO_DATABASE_TEST_URL=<owned disposable database> go test -race -tags=integration ./internal/commercialgeo -run '^TestPostgresCommercialGeoEightTiersAuthorityAndAtomicAuthorization$'
```

The PostgreSQL gate creates independent approved source fixtures, runs governed
writes as restricted admin and decisions as restricted commerce runtime, then
checks all eight tiers, integral-coordinate radius boundaries, replay/restart,
scope isolation, source/ancestry revisions, evidence tampering, identity/role and
attestation revocation, expiry, transaction-lock ordering and rollback protection.
