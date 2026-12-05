# Organization and geographic authority

This package implements PRD 3.1 and 3.2 as governed operational data. Reporting
titles and membership do not grant login roles or administrative capabilities.

The canonical reporting sequence is National Head, Zone Head (NEWS), State Head,
Divisional Head (4), District Head, Regional Head (NEWS), Zonal Head, Marketing
Manager, Area Manager, Field Officer, Delivery Boy and End User. The PRD's ordered
flow conflicts with several direct-superior cells in its responsibility table.
This implementation follows the requested strict ordered twelve-level flow;
those cells are not treated as permission to skip a level. The responsibility
table's extra team titles are not silently promoted to extra hierarchy levels.

Geography uses exactly HQ → Country → State/Province → City/District. Parent-level
and tenant/country consistency are enforced by database foreign keys as well as
domain validation. One tenant HQ and one Country node per tenant/country are
allowed. Country-scoped reads include shared HQ metadata, without exposing other
countries, reporting nodes or memberships. State `zone_code` can be NORTH, EAST,
WEST or SOUTH; it groups jurisdictions without adding a fifth geographic level.
Unknown zone metadata is not guessed from a reporting title.

IDs, kinds, country, levels and role codes are immutable. Parent changes use
explicit revisioned reparent commands. Changes preserve the previous snapshot
and their independent approval receipt in one transaction. NEWS levels support
four unique directions per parent; the Divisional level supports numbers 1–4.
State and District heads are unique for their canonical geographic anchor.

Reporting geographies are independent references inside the same country. This
allows the PRD's Regional tier to have a broader geographic anchor than the
District tier that precedes it in the ordered flow. National/Zone heads anchor
to Country, State heads to State and District/delivery/end-user nodes to City.

HQ/Country creation, metadata updates and reparent operations require the trusted
server-side `Authorization.GlobalAuthority`. It cannot be supplied in a payload.
Every command still needs distinct requester/approver IDs, a reason and a durable
idempotency receipt. The admin executor remains responsible for fresh MFA and
live permission checks before constructing this authorization.

Membership requires an existing active identity in the same tenant. Primary
effective intervals cannot overlap; duplicate intervals for the same node are
also rejected. Ending membership is revisioned and nonretroactive. A planned
assignment can be cancelled at its start, preserving an empty audited interval.
Disabled identities are excluded from effective reads even if an old membership
has not been manually ended. Ending a reporting assignment never changes the
person's account or other application permissions.

`Workspace` contains bounded admin summaries with `has_more`. It is not an
authority source for unbounded audience selection. `GeographyPath`,
`ReportingPath`, `ContainsGeography`, `ContainsReporting` and
`GeographyForPostalCode` read the canonical scoped tree directly.
`MembersInReportingSubtree` uses keyset pages and effective membership dates
against the **current** reporting tree and current active identity authority.
It does not pretend to reconstruct historical parent relationships. History
retains those revisions for audit. Reporting `is_primary` is separate from a
participant's primary job role.

Postal and coordinate validation establish canonical formatting and valid numeric
ranges, not provider geocoding attestation. A city radius requires coordinates.
Vendor distance eligibility must separately use authoritative vendor/customer
address coordinates; absent evidence must not broaden an explicit PRD policy.

Migrations are configuration/000005 and identity/000006. Schema rollback refuses
to discard populated organization audit history. The real PostgreSQL test proves
that guard, and tests an empty down/up pair in a disposable rollback transaction.
