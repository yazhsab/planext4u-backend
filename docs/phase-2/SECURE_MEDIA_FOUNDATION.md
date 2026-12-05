# Secure media lifecycle foundation

BE-P2-008 implements an owner- and tenant-scoped media state machine:

`PENDING_UPLOAD -> PENDING_SCAN -> READY | REJECTED`

Uncompleted grants expire and deletion produces an inaccessible `DELETED`
tombstone. Upload grants last between one and thirty minutes and bind the
object key to the authenticated tenant, subject, purpose, media type, byte
length and SHA-256 digest. Completion compares object-store metadata before a
malware adapter is invoked. A mismatch or infected object is rejected and
deleted; scanner outages retain `PENDING_SCAN` for safe retry.

The repository intentionally returns not-found for cross-tenant and
cross-owner access to avoid identifier enumeration. API responses never expose
object keys. Provider-specific signing, object storage and malware products are
ports; their credentials remain outside this service and repository.

`BE-MEDIA-001` covers the clean path, idempotent completion, grant expiry,
metadata mismatch, malware rejection, retryable scanner failure, deletion and
IDOR denial. The OpenAPI compatibility baseline protects all four v1
operations and terminal states.

BE-009 adds the public presentation boundary without weakening the owner-only
lifecycle above. `POST /v1/media/presentations:resolve` returns only READY,
PUBLIC `CATALOG_IMAGE` assets for the trusted tenant and country. Each response
contains an HTTPS or same-origin URL, content type, intrinsic dimensions,
required alt text, typed responsive variants and a five-minute expiry; missing,
private, rejected and cross-country asset IDs are returned only as unavailable.
The service never exposes or asks a client to derive an object key.

Catalog-image upload grants now require bounded width, height and alt text.
PostgreSQL stores that metadata through migration
`media/000003_browser_presentations`, and the S3 adapter signs GET requests
through the same bounded presentation port. Production storage endpoints and
signing credentials remain environment-specific release configuration.


## Private mobile uploads

Migration `media/000004_private_upload_purposes` adds private purposes for social
images, videos, voice notes, classified images, delivery photos and signatures.
Identity documents retain `IDENTITY_DOCUMENT` and restricted classification.
Only catalog images are eligible for public presentation resolution. Lifecycle
GET, complete and delete also enforce the authenticated country.

| Purpose | Maximum bytes | Accepted content |
| --- | ---: | --- |
| IDENTITY_DOCUMENT | 15 MiB | JPEG, PNG, PDF |
| SOCIAL_IMAGE and CLASSIFIED_IMAGE | 15 MiB | JPEG, PNG, WebP |
| SOCIAL_VIDEO | 100 MiB | MP4, QuickTime input; MP4 processed output |
| SOCIAL_VOICE | 10 MiB | MP4, AAC, M4A |
| DELIVERY_PHOTO | 10 MiB | JPEG, PNG |
| DELIVERY_SIGNATURE | 1 MiB | PNG |

Delivery uploads require `resource_id` containing the delivery task ID. The
fulfillment service validates this binding when accepting evidence. The
transaction service uses `MEDIA_BASE_URL` to consult the media-owned API for
ready state, ownership, country and purpose before accepting onboarding,
social, classified or delivery references. This URL is required outside
local development. Service endpoints must remain on the trusted private
network; caller-supplied scope headers are not a public authentication method.

Object PUTs carry only the returned signed headers and bytes, never application
bearer tokens. `If-None-Match: *` prevents a still-valid upload grant from
replacing an existing object after inspection. Storage must support this
conditional PUT. Checksums bind upload bytes; when the store returns an actual
SHA-256 checksum, it must match the object's metadata.

### Durable private processing

Migration `media/000007_sealed_visual_processing` adds processing receipts and a
leased job queue. Completing a processable upload commits `PENDING_SCAN` and its
job together, returns HTTP 202 promptly, and performs no untracked background
work in the request. The media runtime claims jobs with a two-minute lease;
restarted workers recover unfinished jobs. Asset, upload-session and job
completion commit atomically. Processing outages back off without exposing raw
uploads or inventing successful receipts.

Deletion first commits an inaccessible tombstone together with durable cleanup
work. It removes known current keys after that commit and revisits the exact
asset namespace after upload grants and active worker leases expire. Cleanup
retries survive crashes and remove current raw/sealed descendants without
touching adjacent assets. S3 noncurrent versions retain the configured thirty-day
lifecycle policy; logical deletion does not claim an immediate version purge.

JPEG, PNG and WebP inputs for avatars, social images and listing galleries are
actually decoded with bounded dimensions and pixels, then re-encoded without
source metadata. Social video uses actual FFmpeg/FFprobe processing: a bounded
MP4/MOV input becomes MP4 with H.264/AAC, measured dimensions and duration, no
source metadata, and a maximum two-minute duration. Playlist/concat formats and
external input references are disabled. Commands have bounded output, process
execution and workspace lifetimes; cancellation kills the process group.

Visual outputs use immutable content-addressed `visual-v1` storage keys which
are never issued as client upload targets. Conditional writes accept an existing
output only when its actual bytes and metadata match. The worker inspects and
scans the output before persisting READY, then deletes the original after the
successful database commit. A still-valid original upload URL cannot replace the
sealed output. Legacy READY visual assets without a processing receipt cannot
be read; their owner must complete reprocessing. Migration never fabricates
processing evidence.

The Linux media image includes the required codecs. Configure
`MEDIA_FFMPEG_PATH` and `MEDIA_FFPROBE_PATH` together as absolute executable
paths; production defaults are `/usr/bin/ffmpeg` and `/usr/bin/ffprobe`.
`MEDIA_PROCESSING_INTERVAL` defaults to two seconds and accepts one second to one
minute. Readiness checks verify the real codecs and required encoders. Only the
media container receives the bounded writable workspace; its root filesystem
remains read-only and the runtime drops to UID 65532.

The media task role alone receives bucket-scoped `s3:ListBucket`, needed by both
readiness and scoped cleanup, plus object operations and S3-bound KMS access.
No version deletion permission is granted. See the AWS
[HeadBucket](https://docs.aws.amazon.com/AmazonS3/latest/API/API_HeadBucket.html)
and [ListObjectsV2](https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListObjectsV2.html)
permission requirements.

### Protected privacy processor

Delivery photos, service completion photos and social voice use the protected
privacy processor for their purpose-specific treatment. Configure
`PRIVATE_MEDIA_PROCESSOR_URL` and `PRIVATE_MEDIA_PROCESSOR_TOKEN_FILE` together;
production requires HTTPS and an independent bearer credential. Production also
requires `MEDIA_PRIVATE_READ_KEY_FILE` for domain-bound read authority.

Before calling the processor, the worker verifies the uploaded checksum and
seals the input at a separate `private-v1` work key. It persists that binding
before remote processing; retries never restore raw bytes over an already
processed output. The processor receives only the sealed key and purpose:

```json
{"object_key":"tenants/.../owners/.../media/.../private-v1/<source-sha256>","purpose":"DELIVERY_PHOTO"}
```

The successful response is exactly:

```json
{"processed":true,"purpose":"DELIVERY_PHOTO"}
```

The processor must apply the approved privacy treatment, strip sensitive
metadata, and durably replace the sealed work object with consistent content
type, length, SHA-256 metadata and storage checksum. Processing is idempotent by
work key. The worker inspects and scans the processed object again before
committing READY. An unavailable processor leaves the job pending; raw photos
are never labelled as blurred by a client. Identity documents and signatures
also require their malware scan before use.

Private read descriptors are minted only through the owning domain, with current
ownership, purpose, resource, publication, follow/block, privacy and retention
checks. Descriptors expire within sixty seconds. They expose no storage keys.
Social playback and avatars fetch lazily; backgrounding, route changes, expiry
and changed bindings clear active presentation state.

### Moderated publication

Migration `social/000005_pending_publications` adds PENDING_REVIEW publication
drafts. The customer app saves a story or reel against its uploaded media job.
Quarantined jobs are not visible in the published feed. Approval atomically
publishes pending drafts and starts their TTL; rejection tombstones them. A
user does not need to recapture an upload merely to wait for moderation.

### Validation and deployment gates

The standard backend verification includes private purpose limits, processing
failure behaviour, authenticated processor attestations, scope/purpose/task
reference denial and contract compatibility. PostgreSQL integration tests cover
processed checksum/resource persistence, pending publication approval, and the
new migrations in both directions. Database domain tests use an explicit
media-authority fake; media HTTP authority checks are tested separately.

Live storage/scanner/processor configuration and physical-device capture remain
required before release. Bank tokenization and OCR decisions are separate
integrations: a successful private upload does not mean KYC or bank approval.
The staging and production Terraform examples include the new endpoint and
secret references without embedding credentials.
