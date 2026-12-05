# Private media version erasure

## Unused delivery photo reservation candidate

The India-only `RESERVE_UNUSED_DELIVERY_PHOTO_TOMBSTONE` action records a logical
reservation for one unused ready delivery photo. It does **not** delete storage
versions. Its only accepted receipt status is `PROVIDER_PROOF_REQUIRED`.
The marker disables new media-link issuance. Previously issued provider grants
and cached copies require separate storage/read-fence proof.

The action requires an acknowledged, completed, unshipped Product order, its
exact rider, customer, task, retained photo and different unused photo, and the
unused photo's ready revision 3. Fulfillment, Ordering and Commerce each provide
current owner proofs under held transaction locks. Normal processing must have
completed and released its lease, the upload grant must have expired, the
configured minimum retention must have elapsed, and account deletion must be
effective without a current hold. Missing or malformed history blocks admission.
Historical foreign fixtures remain reference blockers; new admission is `IN` only.

The normal Admin operations path requires two current managed administrators
with Program Setup Publish and fresh MFA. Approval, audit, the immutable marker
and the asset's `DELETED` revision 4 commit together. Referencing the unused photo
after reservation is refused by ALWAYS triggers, including restored/replica
writes and transactions with an older repeatable-read snapshot. The photo used
for delivery evidence remains retained. Ordinary deletion and processing cannot
claim the reserved asset for provider cleanup.

`DATA_ERASURE_UNUSED_DELIVERY_PHOTO_TOMBSTONES_ENABLED` defaults off and requires
`DATA_ERASURE_PRIVATE_MEDIA_VERSIONS_ENABLED`. Logical readiness checks all three
owners' write protections; it is separate from storage-erasure readiness. The
Admin UI shows exact owner identifiers for independent review and retains the
unchanged proposal and correlation ID after an uncertain response. Its immutable,
redacted status remains readable during execution pause through
`GET /admin/api/v1/policies/data-erasure/unused-photo-tombstones/{change_id}`.
That read requires current managed Program Setup Read in the selected tenant and
India, and sends `Cache-Control: no-store`.

The seven new migration pairs are Commerce 30/31, Ordering 32/33, Fulfillment 43,
Admin 12 and Media 21. Applied predecessors remain unchanged. Reversal after
approval/marker history is refused. This candidate is not installed on the
schema352 laptop runtime. Independent original/derived storage fencing, version
purge, durable restore admission/recovery, complete regression qualification and
protected rollout remain required to complete delivery-photo erasure.

## Original identity-document versions

The owner worker processes exact, original identity-document upload keys for one approved tenant, country and subject. An eligible row is a restricted upload at `PENDING_UPLOAD` version 1 or `EXPIRED` version 2. Expiration at version 2 proves it was the first lifecycle transition. The row must have one matching upload session and no processing, resource binding, or legacy cleanup job. Vendor and rider evidence references require a ready asset. Rejected assets and later expiration revisions need separate review because their processors or cleanup calls may still write to the original or derived keys.

Admin approval verifies the current erasure rule and its explicit retention period, active evidence, holds, and effective account deletion. It freezes up to 32 eligible assets and records the approved scope, tombstones and upload fences in a single database transaction. Country and other media purposes retain their existing behavior. A later policy revision requires a new independent approval. That approval can resume the original incomplete jobs and records its own provenance. It cannot widen the frozen set.

The current media runtime issues presigned PUTs directly to S3. It refuses
`MEDIA_PRIVATE_ERASURE_WORKER_ENABLED=true` with this signer. A numeric drain,
URL expiration and a client timeout do not prove that a PUT already admitted
by the provider has stopped. The normal upload and signed read-only assessment
paths stay available.

Run `media check-private-storage <tenant-uuid>` in the media runtime environment
to check storage independently of the worker. It performs read-only requests
and reports versioning, Object Lock configuration, a one-entry version listing
under a fresh exact synthetic key in the selected tenant, and whether enabled
current/noncurrent lifecycle expiration can overlap that tenant's owner
namespace. The output contains no keys, bucket names, object IDs or credentials.
Exit code 0 confirms only those read checks. Erasure readiness remains false.
Bucket-scoped access needs `s3:GetBucketVersioning`,
`s3:GetBucketObjectLockConfiguration` and `s3:GetLifecycleConfiguration`.
Grant `s3:ListBucketVersions` only with a prefix condition scoped to the intended
tenant owner keys. The preflight needs no write or version-delete permissions.

The existing AWS Terraform lifecycle expires current and noncurrent versions
across the media bucket independently of the per-country owner policy. The
current object keys do not encode purpose. A production deployment must first
isolate governed originals into a dedicated bucket or enforceable purpose
prefix with independent lifecycle and backup controls. Preserve existing grants,
versions and legal holds during that cutover. The worker needs
`s3:GetObjectVersion`, `s3:GetObjectRetention`, `s3:GetObjectLegalHold` and
`s3:DeleteObjectVersion` only for its authorized storage scope. Governance bypass
remains excluded.

The provider package implements a separately configured AWS barrier path.
`S3PrivateBarrierBucketPolicy` generates the exact deny policy for a dedicated
original-only bucket. It requires create-only conditional writes from the
upload role and conditional writes from a distinct worker role. It denies
unversioned deletes, replication, copies, governance bypass, and alternate
version deletion. Do not grant multipart permissions or reuse this bucket
for processing outputs. The policy grants nothing on its own. Install the
generated document through a separate deployment authority and restrict
policy, lifecycle, versioning and replication changes outside the service roles.

Run `media check-private-barrier <tenant-uuid>` under the intended AWS read
identity to verify the dedicated scope without starting any worker. Set
`AWS_REGION`, `MEDIA_PRIVATE_BARRIER_BUCKET`,
`MEDIA_PRIVATE_BARRIER_UPLOAD_ROLE_ARN`, and
`MEDIA_PRIVATE_BARRIER_WORKER_ROLE_ARN`. Set `MEDIA_BUCKET` to the current
upload bucket when running alongside the service so the probe can reject
shared storage. The probe checks the policy readback, replication, versioning,
Object Lock configuration, lifecycle, and scoped version listing. It requires
no seal key and returns only read-check and activation booleans.

`NewS3PrivateBarrierPurger` requires the default AWS endpoint, the expected
policy on readback, enabled versioning, no overlapping expiration, no
replication, and a protected 32–64 byte seal key. The worker role also needs
bucket policy and replication configuration reads, exact-key HEAD and
conditional PUT, and the version protection permissions above. The purger
checks the current provider configuration before mutation. It rechecks all
historical payload ages and provider holds, then installs or rediscovers an
authenticated empty barrier. It verifies that the barrier is current before
deleting explicitly listed versions, and again after verifying that no
payload or delete marker remains. A timeout or lost acknowledgement preserves
remaining payload until a fresh attempt can verify the same barrier.

In isolated tests, MinIO serialized a slow already-admitted PUT and the
conditional barrier. The bounded barrier attempt timed out, the late writer
committed, and the stale create-only write failed. An authorized conditional
replacement later installed the barrier and rejected replay of the signed
upload. This MinIO release rejected the AWS bucket policy. The library is
separate from the existing worker startup and upload routing. A managed AWS
deployment needs isolated role and race acceptance, a cutover that accounts
for legacy writers, and approval for retaining the opaque key and empty
barrier across backups and restores. An alternative ingress needs a
provider-backed total accepted-PUT bound and exclusion of alternate writers.
[Presigned URL expiration](https://docs.aws.amazon.com/AmazonS3/latest/userguide/using-presigned-url.html),
[conditional write enforcement](https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes-enforce.html),
[versioned conditional write behavior](https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes.html).

The worker claims a durable lease after the upload grant and configured drain have elapsed. It rechecks the exact active approval, current retention policy, holds, account eligibility, tombstone and upload session before invoking the provider. Shared registry and identity locks stay held during the bounded provider call. The provider checks each data version against the retention cutoff and object protection, deletes by version ID, and verifies the exact key listing. A lost completion can retry the same immutable key after lease expiry.

The scoped status is `QUEUED`, `RUNNING`, `RETRY`, `BLOCKED` or `VERIFIED`. Verified means the worker recorded completion for every frozen key. The owner retains immutable request, tombstone and verification records. Restore procedures need independent retention of these records and verification before a restored namespace serves requests.

## Ready identity document originals

Migrations Supply 10, Fulfillment 26, Admin 6 and Media 11 add the separate `ERASE_READY_IDENTITY_DOCUMENT_VERSIONS` approval. Its selected-country scope is restricted identity documents that reached the canonical ready revision with exactly one matching completed upload, the original object key, and no processing job or derivative. It preserves the ready and upload completion timestamps as retention evidence. It excludes originals with live or replayed vendor or rider references. Exact asset fences prevent an in-flight onboarding write from racing approval or a later write from attaching a tombstoned original. The worker rechecks both owner sources and current policy before contacting storage and again before recording verification.

The ready action needs `DATA_ERASURE_READY_IDENTITY_DOCUMENTS_ENABLED=true` alongside the existing Admin private-media approval flag. It uses the Media 11 worker authority when `MEDIA_PRIVATE_ERASURE_INCLUDE_READY_IDENTITY_DOCUMENTS=true` alongside the existing worker settings. Both settings default off. The earlier pending and first-expired approval keeps its original scope. An incomplete ready-only round can only be reapproved through the ready action. A legacy worker cannot claim a ready job. A new worker may drain the older approved rounds. Schema rollback is blocked after ready approval or job history has been recorded. Storage activation still requires the write protections and acceptance checks above. Derived and resource-bound media require separate owner and provider proof.

## Unused delivery signature originals

Fulfillment 28 and 29, Media 12 and 13, and Admin 7 protect ready delivery signatures from ordinary deletion and add the separate `ERASE_UNUSED_DELIVERY_SIGNATURE_VERSIONS` approval. Eligibility requires an original signature at ready revision 3 with its matching upload session and a binding to a delivered task whose completion event was acknowledged. The owner proof checks the task, idempotency receipts, and delivery outbox for a signature reference. A signature used as delivery evidence remains under retention. Source writes and approval use the same transaction fences, and the worker repeats the proof under the current retention policy and holds before contacting storage.

Media 20 protects delivery photos once they have reached ready state or carry
sealed processing evidence. Ordinary owner deletion returns
`MEDIA_RETENTION_REQUIRED` for ready photos. A processing worker can finish
sealing a blurred derivative, acknowledge its existing lease, and remove its
raw input through the normal processing flow. Owners can still discard unused
uploads that never became ready. The migration refuses installation while an
older ready-photo cleanup job is unresolved. Processed photos without a
confirmed reference remain held until all source owners can prove unused
status under a shared write fence.

Media 26 closes abandoned bound photo grants in the normal Media maintenance
loop when bound photo storage is configured. It uses the database clock and
current restore admission to close up to 32 overdue, unqueued grants at a time.
The batch includes earlier bound storage generations of the same tenant and
skips assets held by another transaction. Closure records the original
namespace and the upload session's exact completion time in the existing
immutable provenance. It issues no storage calls. Retention and an independent
erasure approval still govern any physical versions left by the grant.

The signature queue has independent approval, status, and worker authority. Admin admission defaults off through `DATA_ERASURE_UNUSED_DELIVERY_SIGNATURES_ENABLED`. Keep admission disabled until the exact original storage namespace has independently verified versioning and a write fence, and restore procedures preserve or reconcile the erasure receipts before serving restored data. The current direct presigned-upload runtime does not start a signature purge worker. The isolated versioned-storage test exercises deletion of synthetic versions through the same worker authority.

## Original signature storage binding

Media 14 can bind new delivery signature grants to a provisioned storage generation. The binding records the tenant, country, rider, task, exact original key, namespace fingerprint and grant timestamps before returning the upload URL. Completion requires the provider's full-object SHA-256 and non-null version ID. Media reads that exact version, verifies the bytes, and sends a bounded authenticated binary request to the scanner. A clean result records the provider seal, completes the grant, and marks the asset READY in one transaction. Retryable scanner failures preserve the pending scan. Rejected and expired bound grants retain their storage provenance for governed handling.

`MEDIA_SIGNATURE_ORIGINAL_STORAGE_ENABLED` defaults to `false`. To route a provisioned scope, supply `MEDIA_SIGNATURE_ORIGINAL_NAMESPACE_ID`, `MEDIA_SIGNATURE_ORIGINAL_TENANT_ID`, `MEDIA_SIGNATURE_ORIGINAL_COUNTRY`, `MEDIA_SIGNATURE_ORIGINAL_AWS_PARTITION`, `MEDIA_SIGNATURE_ORIGINAL_AWS_ACCOUNT_ID`, `MEDIA_SIGNATURE_ORIGINAL_AWS_REGION`, `MEDIA_SIGNATURE_ORIGINAL_BUCKET`, `MEDIA_SIGNATURE_ORIGINAL_UPLOAD_ROLE_ARN`, `MEDIA_SIGNATURE_ORIGINAL_WORKER_ROLE_ARN`, `MEDIA_SIGNATURE_ORIGINAL_SCANNER_URL` and `MEDIA_SIGNATURE_ORIGINAL_SCANNER_TOKEN_FILE`. The scanner must accept HTTPS `POST` with `application/octet-stream` and a separate bearer credential. Its response uses the existing `clean` and `reason_code` contract. Media assumes the scoped upload role and verifies the dedicated bucket's owner, region, versioning, policy, generation tag, lifecycle and replication. The shared bucket and custom S3 endpoints are excluded from this route.

Provision the exact fingerprint as the Media database owner. Hash the newline-separated UTF-8 values `P4U_SIGNATURE_ORIGINAL_V1`, `AWS_S3_VERSIONED`, generation UUID, tenant UUID, country, AWS partition, AWS account, region, bucket and `tenants/<tenant-uuid>/owners/` with SHA-256. Use lowercase hex and omit a trailing newline. Set the bucket tag `planext4u:signature-storage-generation` to the same generation UUID and protect the tag from changes outside the storage provisioning role. Use one generation per Media process. Finish or expire outstanding grants before rotating that process to a new generation, and retain each recorded namespace for later reconciliation. Registered scopes require bound uploads, including when the route's settings are missing. Legacy signatures retain their existing upload and read routing and lack the new provider proof. Media 13's erasure queue excludes bound signatures until the worker can verify their storage anchor and independently retain its receipts.

## Erasure of storage-bound originals

Platform 21, Admin 8 and Media 15 add a dedicated worker role and the separate `ERASE_BOUND_DELIVERY_SIGNATURE_VERSIONS` approval. Approval binds the rider, country, policy revision, evidence, provider generation and descriptor digest. The separate queue freezes the exact READY storage anchor and delivery closure proof before the tombstone commits. A later independent approval can resume the same reservation under current policy. The ordinary Media runtime and the legacy erasure worker have no access to the bound queue.

The bound worker rechecks account eligibility, policy, holds, source references and the frozen asset under owner locks. It obtains a signed checkpoint acknowledgement for the exact PENDING receipt before the first provider mutation. The provider uses the dedicated worker role, verifies the original version and checksum, and keeps an authenticated empty barrier current. The worker obtains a signed checkpoint acknowledgement for the VERIFIED receipt before it commits the job result. Lost acknowledgements preserve the exact reservation and use the stricter of the retained and current cutoffs. The status route exposes aggregate state without storage paths or receipt contents.

`DATA_ERASURE_BOUND_DELIVERY_SIGNATURES_ENABLED` defaults to `false`. Keep the Media owner scope disabled until the dedicated provider, independently retained checkpoint store, worker process and restore procedure pass acceptance. The worker role starts without a login or members. The laptop's active unversioned store remains outside the bound route. Restore still requires reconciling current provider and journal state with the restored database before the affected scope serves requests.

## Restore admission for storage-bound originals

Close affected traffic before restoring the database or object storage. The restore authority pins the latest independently protected signed checkpoint and assigns a new incident UUID. Reuse that incident UUID for retries of the same restore. A later restore requires fresh provider observations even when it uses the same signed checkpoint.

On the staged database, `media-erasure-restore preview` validates the independent pin and complete journal. `reconcile` commits quarantine before replaying exact tombstones through the Media owner. It preserves the prior source facts and leaves approvals and jobs in their historical state. Pending records and unverified provider state keep the scope closed. The separate read-only AWS role confirms that the exact original authenticated empty barrier remains current and is the only provider version at that key. An already imported job is fenced from worker claims. A later eligible upload can receive an independent reservation.

`MEDIA_SIGNATURE_RESTORE_ADMISSION_CONFIG_FILE` points to a read-only deployment JSON object with a `scopes` array. Each entry supplies absolute `pin_file`, `checkpoint_store` and `verification_key_file` paths. Use the independently retained incident pin and a raw Ed25519 public key for each protected namespace. Media verifies the pinned current signed checkpoint and exact owner release at startup. Its readiness and signature requests continue to check the database's required scopes and released incident. A configured original-upload route needs its exact admitted namespace fingerprint. Keep the trusted pins and checkpoint store outside database and provider restore operations. After the checkpoint advances, a restart requires the current pinned head and an exact owner release.

## Recovery of a retained original

Platform 22, Admin 9 and Media 17 add the separately gated
`RECOVER_BOUND_DELIVERY_SIGNATURE_VERSIONS` action. Its target is the rider
account. Copy the restore incident ID, checkpoint generation and digest,
inventory digest, namespace and descriptor, and the exact asset, anchor and
pending receipt from the independently retained incident. Use the current
country policy revision and evidence. Both administrators need fresh MFA
and managed Program Setup publication permission.

The owner checks the latest unreleased incident, exact local tombstone,
current evidence and holds, account eligibility, and delivery custody. It
requires a strictly newer policy revision and records one immutable
reservation. Operations displays `PREPARED` after approval. This is the
record of approval for the identified asset. Execution and restore release
have their own gates. The ordinary erasure worker cannot claim a recovery
reservation. `DATA_ERASURE_BOUND_SIGNATURE_RESTORE_RECOVERY_ENABLED`
defaults to `false` and depends on the Admin private-media approval flag.

The staged provider broker requires the independently protected fresh
PENDING receipt and the original pinned receipt. Its exact bucket policy
denies ordinary upload and version deletion during recovery. A separately
operated authority must also verify that earlier requests have drained.
The broker uses distinct sessions for the empty barrier and the exact
historical version deletion. The serving gate remains closed until the
independent authority protects the VERIFIED receipt and the restore owner
reconciles a separately pinned successor incident.
