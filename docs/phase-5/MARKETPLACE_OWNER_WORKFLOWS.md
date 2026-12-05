# Marketplace owner workflows

Updated: 2026-11-04.

`GET /v1/homes/owned` and `GET /v1/classifieds/owned` recover the authenticated
customer's saved listings, including drafts, pending review, expired records and
withdrawals. Public browse DTOs exclude owner identity, precise property
coordinates, encrypted contact and raw storage information. Private image
identifiers are paired with listing-scoped resolve paths; they are not bearer
read capabilities. Owner and activity pages use bounded, scope-bound keyset
cursors. Mobile detects page loops/overflow rather than silently truncating.

`GET /v1/homes/inquiries` and `/v1/homes/visits` expose persisted activity only
to the actual buyer/visitor and current listing owner. Inquiry transitions allow
the owner to answer an open inquiry with a real response, and either party to
close it. A visit can be confirmed/declined by the owner while it is still future
and the home is active with current owner verification. Either party can cancel
a requested/confirmed visit even after verification is revoked. Completion is
owner-only and cannot occur before the scheduled time. Strict transition JSON,
`If-Match` and stable `Idempotency-Key` are required; changing a command's
revision or content under the same key conflicts.

Owners edit through `POST /v1/{homes|classifieds}/listings/{listing_id}/edit`.
The body is the editable property/ad facts, with no status, verification,
report-count, entitlement or publication-deadline override. Home facts and media
references are validated again; edits to an active home require current verified
owner authority. A changed property invalidates its cached market valuation.
An ad contact can be omitted or empty to preserve the encrypted contact; replacing
it encrypts the new value and updates only its masked projection. Edits never
extend publication expiry or paid-promotion deadlines, change the purchase
reference, clear reports, or bypass pending/moderation state. Expired ads require
the separate repost command to obtain a new ordinary publication lifetime.

`POST .../withdraw` accepts exactly `{}` with revision and idempotency headers.
Home withdrawal uses `CLOSED`; classified withdrawal uses `WITHDRAWN`, distinct
from moderation removal. A withdrawn record stays in the owner's history and
cannot be republished, edited or reposted. Existing activity history remains
available to its actual parties. Public detail, contact, new inquiries, visits
and image resolution immediately reject withdrawn listings. Short-lived image
capabilities already issued expire on their original deadline. Moderation must
preserve owner withdrawal, including during a restore action.

Mobile My listings provides prefilled edit forms, private image replacement/
removal, publication/repost, verified owner checkout, promotion and a concrete
withdrawal confirmation. Inquiries and visits use server-advertised actions and
real text/date/time input. Ambiguous commands retain their idempotency key.
Forms keep controllers in their owning State and dispose them with the route.

Apply local_verticals migrations 4–7 before deploying this runtime. Migration4
adds owner/activity queues, revisions and typed decisions; migration5 adds the
hosted owner authority; migration6 adds paid purchase evidence; migration7 adds
the separate withdrawal state. Down migrations refuse to discard decisions,
purchase evidence or withdrawals that require preservation. Test this on a
staging copy before rollout; the isolated PostgreSQL acceptance suite is
`LOCAL_VERTICALS_DATABASE_TEST_URL=... go test -tags integration -race
./internal/localverticals` against a disposable database.
