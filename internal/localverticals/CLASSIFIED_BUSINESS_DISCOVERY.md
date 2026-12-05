# Classified business discovery

This implements PRD sections 2.4 and 2.5. A selected registered boundary filters
the listing's actual origin; it never broadens a business's separately governed
reach. Personal USER listings need no commercial viewer address. An owner with
a vendor role, application or historical VENDOR listing cannot choose USER to
bypass business authority.

Business discovery is enabled only by `EnableClassifiedVendorDiscovery()` after
the paired reader migrations and `ClassifiedGeographyReady(ctx)` pass. Existing
private registered-geography behavior remains available without the new reader
grants. Disabling business discovery denies business detail/contact/media by
known ID; it does not restore the legacy broad read path. Owner management is
unchanged.

## Authority

The source must have a current VENDOR identity, explicit ONLINE participant
enrollment, an APPROVED verified vendor application at the exact attested
revision, active geography ancestry and unexpired governed origin evidence.
Disabled/effectively deleted identities and missing legacy participant rows do
not qualify. The physical head and JSON evidence must agree. Local tiers compare
unrounded distance with 2,000/5,000/10,000 metres. Bronze uses explicit district
assignments, Silver state, Gold the explicit zone, Platinum at least two explicit
states including the origin, and Diamond the same country. No supplied GPS,
listing locality string, customer distance or estimated distance grants reach.

A selected viewer address must belong to the current CUSTOMER, remain active
and serviceable, match the exact independent address revision/content hash, and
have current governed geocoding/postal/city evidence. Customer labels/localities
are returned only to that customer. Public listings expose no address lines,
coordinates, source evidence or authority fingerprints.

READ COMMITTED transactions acquire shared organization then commercialgeo locks
before reading source facts. All nested source queries use the held transaction;
MaxConns1 gates prove no owner-pool reborrow. Fresh database time protects expiry
after a lock wait. Dependency/grant failures propagate as errors, not empty stock.
Media validation/presentation calls run after releasing the source transaction;
source proof is checked again before presentation and after its response. Late
revoked results are discarded. Returned private reads are bounded by one minute
and the listing/reach/address expiry; previously delivered media is not claimed
to be remotely erased.

## Public contracts

* `GET /v1/classifieds/viewer-locations?limit=20&cursor=...` is CUSTOMER-only and
  returns `{items:[{address_id,label,locality,city_id,city_name}],next_cursor?}`.
* `GET /v1/classifieds/listings` preserves existing query, registered-geography,
  jobs and matrimony filters, adding optional `viewer_address_id`. Omit it to
  browse personal listings. Business results include existing `publisher_kind`
  and `vendor_tier`; selecting a location also permits personal results.
* `GET /v1/classifieds/listings/{id}?viewer_address_id=...` uses the same audience
  authority. Business reads without a verified selected address are denied.
* `POST /v1/classifieds/listings/{id}/contact?viewer_address_id=...` preserves the
  explicit `{channel,consent}` body. Selection never implies contact consent.
* `POST /v1/classifieds/listings/{id}/media/{asset_id}:resolve?viewer_address_id=...`
  preserves the empty `{}` body and existing private-presentation response.
* `POST /v1/classifieds/listings/{id}/reports?viewer_address_id=...` preserves the
  reason/details body and validates current reach before any report mutation or
  content response. Replays recheck authority and return the current listing;
  the selected address is bound to the original command when supplied.

Both list cursors and viewer-location cursors are encrypted/authenticated,
bounded and purpose/scope specific. Search cursors also bind the complete filter
and current address-authority fingerprint. Changing actor, tenant, country,
filter, selected address or its attestation requires a fresh first page. Each
request scans at most 1,000 candidates and can return an empty page with an opaque
continuation when skipped historical entries exhaust that budget. Page size is
bounded; mobile must follow the continuation without interpreting it.

## Cohort and validation

Existing identity11 and supply6 remain byte-identical to accepted203. New SQL is
identity15, configuration16 and commerce12, after accepted205 identity14/config15
for contiguous migration history. No migration enables a vendor, attestation,
financial rate, business policy or demo data. After admitting business listings,
rollback must retain these read guards or deny all business reads; old203 binaries
that lack the guarded known-ID paths are not a safe privacy rollback.

`CLASSIFIED_BUSINESS_DATABASE_TEST_URL` runs three actual restricted PostgreSQL
race gates: eight tiers/public projections; current authority/media races/grant
outages/expiry; and encrypted pagination/address updates/bounded candidates.
Existing classified listings, registered geography and commercial geography gates
also pass on the paired208 cohort. Synthetic owner-local source fixtures are
confined to disposable databases; media transport is a test-only boundary and is
not evidence of a real merchant approval, real GPS or actual uploaded photograph.
