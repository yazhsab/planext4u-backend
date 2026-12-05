# Sealed social visual media

Published post images/videos and story/reel visuals have protected read paths:

- `POST /v1/social/posts/{post_id}/media/{asset_id}/resolve`
- `POST /v1/social/ephemeral/{content_id}/media/resolve`

Both accept a strict empty JSON body. The post resolver checks the asset belongs
to the canonical published post; the ephemeral resolver derives its asset from
the canonical published content and clean, ready media job. Current tenant,
country, ownership, privacy/accepted follow, both-direction blocks, mute and
expiry/retention rules are checked before signing and again after the remote
media call. Even owners cannot read unpublished visuals through these audience
routes. Avatar resolution is separately bound to the current profile avatar.

The result contains an HTTPS URL, actual content type/dimensions, expiry and
actual video duration where applicable. A capability is bound to its requester,
domain object, asset, purpose and audience; it lasts at most 60 seconds and cannot
outlive applicable ephemeral retention. Revocation denies subsequent resolves;
an already issued storage URL remains usable until its short expiry. No generic
social asset URL or public S3 path is exposed.

## Processing and compatibility

Media completion persists a scoped processing job and returns HTTP 202 with
`PENDING_SCAN`. The worker uses a two-minute lease, scoped version checks and an
atomic asset/job completion. Restart resumes durable work; retries cannot steal
an active lease or replace a completed immutable output. Clients keep only the
opaque pending asset ID and resume it; completion no longer implies synchronous
codec/scanner success.

JPEG/PNG/WebP images are actually decoded and re-encoded without metadata.
Avatar, social, home and classified images share this bounded codec. MP4 input
is probed and transcoded with actual ffmpeg/ffprobe to bounded H.264/AAC MP4;
playlist/concat autodetection, network protocols and external data references
are disabled. Video work has bounded process time/output, process-group
cancellation and private temporary-file cleanup. Production requires configured
codec binaries, libx264/AAC support and a bounded writable private workspace.

Visual outputs use a never-presigned, content-addressed
`<upload-key>/visual-v1/<output-sha256>` key. Actual dimensions, duration and
`processed_at`/`visual_processing_version` are committed only after output
inspection and scanning. Conditional S3 writes accept a lost-acknowledgement
retry only for an exact existing checksum/type/size match. Raw upload cleanup
happens after the durable commit; replaying an old PUT cannot overwrite the
served object.

Explicit deletion commits the scoped tombstone and durable cleanup intent before
removing the currently referenced object. A running codec cannot publish over
that tombstone. Cleanup waits until the upload grant and any active bounded
worker lease have elapsed, then removes current keys only under the exact
canonical asset namespace. Failed cleanup retries after restart; it cannot
remove a neighboring asset or delete a candidate merely because an unrelated
acknowledgement failed. S3 noncurrent versions remain subject to the existing
30-day version-retention lifecycle; deletion does not claim an immediate
physical purge of historical versions. Replayed raw uploads during their grant
window are included in the deferred cleanup.

POD/service photos and voice remain environment-owned external processing
integrations. The worker first conditionally seals the verified source at
`<upload-key>/private-v1/<source-sha256>`; only that server-owned work key is sent
to the processor, inspected, scanned and served. The marker records actual
successful processing, not an invented migration result. Legacy `READY` rows
without the required seal fail closed and can be explicitly reprocessed through
completion. There is no fabricated historical backfill.

Mobile post galleries resolve lazily. Only the selected gallery item resolves;
videos require explicit playback. Expiry, background, hidden routes and disposal
clear read capabilities, evict image cache entries and dispose players. Neither
signed URLs nor media bytes are persisted for later replay.

## Validation and deployment evidence

- `SOCIAL_VISUAL_DATABASE_TEST_URL` /
  `TestPostgresSocialVisualReadsUseActualSealedAssetsAndLivePrivacy`: real
  PostgreSQL, actual image processing, exact binding, live privacy/follow/block
  revocation, in-flight policy changes, scope denial, expiry/highlights,
  unpublished denial and legacy reprocessing. Evidence:
  `/private/tmp/p4u-social-visual-reads-pg.log`.
- `MEDIA_PROCESSING_DATABASE_TEST_URL` /
  `TestPostgresMediaProcessingQueueAtomicRestartLeasesAndScope`: atomic restart,
  leases, version/token checks and scope isolation.
- `TestProcessingDeletionPreventsInflightPublicationAndRecoversScopedCleanup`
  covers a codec writing after deletion, denied publication, transient cleanup
  failure, restart and neighboring-asset isolation. The real object-store gate
  `TestS3AdapterPresignInspectAndDeleteAgainstObjectStore` additionally checks
  six private source MIME types, conditional S3 copies and exact-prefix cleanup.
  Evidence: `/private/tmp/p4u-media-delete-worker-race.log` and
  `/private/tmp/p4u-private-processor-actual-s3.log`.
- `MEDIA_CODEC_TEST_REQUIRED=1` makes actual codec availability mandatory.
  `TestLocalVisualProcessorActualMP4SanitizationAndAsyncRestart` exercises a real
  60-second 1080p clip, queued request/restart, metadata removal and immutable
  output. `TestVisualProcessorCancellationKillsGroupAndCleansWorkspace` proves a
  live child is killed and separately verifies real-codec cancellation cleanup.
  Evidence: `/private/tmp/p4u-media-cancellation-proof.log` and
  `/private/tmp/p4u-linux-codec-tests.log`.
- Shared mobile visual tests cover lazy resolution, playback, hidden/background
  revocation, stale in-flight responses, expiry and unsafe descriptor denial.
  Upload tests reject unsealed ready responses and resume the same opaque asset.
  Evidence: `/private/tmp/p4u-social-visual-mobile-tests.log` and
  `/private/tmp/p4u-visual-private-upload-mobile-tests.log`.

These source and isolated gates do not establish deployed provider acceptance.
Each environment still needs actual private bucket/KMS/IAM and read authority,
malware scanner and external POD/service/voice processor acceptance, retention
and deletion verification, observability, and representative device playback
and privacy checks. Missing dependencies stay pending/unavailable; they do not
produce synthetic clean or processed results.
