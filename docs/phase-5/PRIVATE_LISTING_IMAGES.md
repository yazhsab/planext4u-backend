# Private listing images

Home and classified photos use private `HOME_LISTING` and `CLASSIFIED_IMAGE`
assets. Only canonical owners can bind their matching ready assets to a listing.
Creation, edits and publication validate these references; raw object keys and
unsigned storage URLs are never accepted in listing JSON. Public DTOs contain
opaque asset identifiers with a listing-scoped resolve path, empty URL/MIME and
zero dimensions when unknown. Clients resolve the descriptor lazily through that
path. The authority checks current listing publication, scope, binding, classified
expiry and current home-owner verification, then issues a short-lived image
capability. A public read cannot outlive the listing/verification deadline.
Generic source-asset resolution does not grant access to listing private purposes.

The configured object processor must decode/re-encode listing images and remove
metadata, including EXIF location. Its request explicitly includes
`strip_metadata:true,reencode_image:true`; completion requires attested
`processed:true`, matching `purpose`, `metadata_stripped:true,decoded_image:true`.
The media service inspects the processed object, re-runs scanning, and persists
`processed_at` only after success. A missing processor or incomplete attestation
fails closed. Media migration6 adds this marker without falsely backfilling old
images. Historical ready listing assets without it cannot be referenced or read;
owner completion safely reprocesses them, including after the original upload
lease expires. A completed sanitized asset is not reprocessed on idempotent retry.

The mobile capture pipeline stores an opaque pending image ID immediately after
PUT, before asynchronous completion/scanning. It uses a distinct encrypted store
scoped to authenticated tenant/country/identity. Retry and app restart resume the
same asset without capturing another photo or repeating PUT. Terminal references
are removed; signout serializes pending writes before clearing scope. Neither
raw image bytes nor signed read/upload URLs are persisted. Unsaved listing form
facts are not an implied durable draft; saved backend drafts are recovered from
My listings. Galleries evict private cached images on expiry, background and
route disposal. Dimensions are not invented.

Media unit/race and isolated PostgreSQL tests cover sanitization attestation,
legacy denial/reprocessing, persisted markers, owner/scope binding and private
read boundaries. Pinned Flutter tests cover scanner timeout, same-asset retry,
encrypted restart, signout and real listing capture. Processor implementation,
metadata/privacy assessment and representative real-device gallery acceptance
must be verified for each deployment.
