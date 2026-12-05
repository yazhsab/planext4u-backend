# Private profile avatars

The customer profile editor captures a real camera image, decodes it to obtain
its dimensions, and uploads it with the private `AVATAR` purpose. Camera
metadata is removed by normalization. Upload completion queues server processing;
the profile cannot bind a pending, rejected, unprocessed, or other owner's asset.
Saving the profile uses its revision and the same retry key after an ambiguous
response. Removing the avatar clears the profile binding.

The shared image worker decodes bounded JPEG, PNG, or WebP input and re-encodes
JPEG/PNG without embedded metadata. It records actual dimensions, size and
checksum only after inspecting and scanning the processed output. Output is
written conditionally to `<upload-key>/visual-v1/<output-sha256>`, which was never
presigned for client writes. An old upload URL cannot replace the served image.
Existing objects are accepted on retry only when their type, size and checksum
match exactly. Historical `READY` rows without an actual processing receipt do
not become trusted through a migration; they require processing.

`POST /v1/social/profiles/{profile_id}/avatar:resolve` accepts the expected
`asset_id`. It verifies the current profile binding, tenant, country, privacy,
accepted follow and both directions of blocking before and after consulting the
media authority. Its capability is bound to the requester, profile, owner,
asset, `AVATAR` purpose and `SOCIAL_AVATAR` audience. The response contains an
HTTPS URL, actual dimensions and an expiry no more than 60 seconds away. A
previously issued storage URL remains usable until that short expiry; subsequent
resolution observes revoked access.

Mobile readers resolve lazily for visible avatars. Backgrounding, replacement,
expiry and disposal clear the capability and evict its image cache entry.
Resuming reauthorizes rather than accepting a response started before
suspension. Upload recovery persists only an encrypted opaque asset ID. A
processing upload resumes from that ID after restart without fabricating bytes
or repeating the object PUT. The reference is acknowledged only after the
profile save actually binds it, and explicit recapture discards the old local
pending reference. Native camera temporary files and memory previews are
cleared after use.

Validation:

- `SOCIAL_AVATAR_DATABASE_TEST_URL` enables
  `TestPostgresAvatarRequiresActualOwnedProcessedImageAndCurrentPrivacy`.
  It uses real PostgreSQL and actual image processing to verify wrong-owner,
  pending media, private-profile, accepted-follow, block, in-flight revocation,
  scope, deletion and expiry denial.
- `TestProcessPrivateImageUsesActualPixelsAndSealedMetadataFreeOutput` and
  `TestProcessPrivateImageRejectsInvalidOrExcessiveImagesBeforeWriting` verify
  actual JPEG/PNG/WebP decoding, metadata removal and allocation limits.
- `TestS3AdapterPresignInspectAndDeleteAgainstObjectStore`, enabled with the
  existing `MEDIA_S3_TEST_*` settings, verifies bounded processing reads,
  conditional immutable writes, exact retries, conflicting writes and original
  upload preservation against an actual object store.
- `social_avatar_test.dart` covers scoped reads, unsafe or expired receipts,
  opaque-ID restart, missing bytes, actual readiness, closed-session capture,
  editor staging and suspension. `avatar_capture_test.dart` verifies actual
  native image decoding, cancellation, malformed bytes and temporary cleanup.

These tests validate source and isolated services. Environment acceptance still
requires the configured private bucket, scanner, signer, retention policy and
camera permissions on representative devices.
