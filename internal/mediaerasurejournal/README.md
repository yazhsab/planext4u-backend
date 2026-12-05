# Independent media erasure receipts

The default journal accepts unused delivery signature originals at retained
revision 3 and tombstone revision 4. A separate India photo journal binds both
the original and processed image at those revisions. Each asset has one immutable scope and
storage anchor across approvals. An executing policy revision can belong to one
approval for that asset. The PENDING receipt binds that approval to the exact
scope, task, original provider version and full-object SHA-256, namespace
descriptor digest, retention cutoff and owner policy evidence. The VERIFIED
receipt links to the canonical PENDING digest and records when the worker
verified the exact provider observation. A receipt contains no object bytes,
path, URL, credentials or storage inventory.

The worker must wait for a successful PENDING append before its first provider
mutation. After provider verification, the worker can durably append VERIFIED
before committing the local job result. Retries use the existing PENDING receipt
and the stricter of its cutoff and the fresh owner-authorized cutoff. The
VERIFIED observation describes the provider at that time. Recovery must verify
the current namespace before relying on that observation after a restore.
The journal never authorizes provider mutations.

`ProvisionDirectory` is an explicit operator action for a new pre-existing
0700 directory. Provision the mount, journal UUID and random 32-byte key
independently of the application database and object namespace. Keep those
credentials and the latest receipt history outside their restore failure domain.
`OpenDirectory` verifies the pre-provisioned identity and never initializes an
empty or missing mount. The directory implementation requires same-filesystem
exclusive hard links, file sync and directory sync. Files are encrypted and
authenticated under AES-GCM with the journal, file kind and exact index bound
to the authenticated data. Published files are never replaced or removed by
the journal. Grant filesystem write access only to the trusted journal writer.
Protect the volume and key against rollback or tampering outside that writer's
process, and retain recoverable history at least as long as all backups
containing the corresponding data.

`CheckMount` verifies the mounted directory identity. `ErrNotFound` means only
that one exact receipt is absent on the authenticated current mount. Neither
is a restore acceptance signal. A missing prerequisite for a present
receipt, invalid authentication or conflicting identity returns a distinct
error. Before reopening a restored scope, the restore authority still needs
the independently retained latest checkpoint, complete receipt reconciliation,
current provider checks and an enforced traffic gate. This package has no
runtime activation wiring.

## Checkpoints and restore inventory

### Original-and-derived delivery photo records

Use `ProvisionDeliveryPhotoDirectory` and `OpenDeliveryPhotoDirectory` for the
separate `p4u-media-erasure-photo-journal-v1` format. The ordinary signature open
and provision APIs refuse this format. Encryption authenticates the cohort
format as well as the journal ID and record index, so copying signature records
to a photo mount cannot change their meaning.

A photo anchor is restricted to `IN`. Its original version and full-object
checksum use the existing provider fields. `PhotoBundle` adds the exact order,
customer, different retained delivery photo, `private-v1` processing version,
derived provider version and derived checksum. Both versions must be numbered;
missing, unversioned or malformed provenance is rejected. The complete bundle
stays immutable across reapprovals. The existing 4 KiB encrypted-record bound is
unchanged and accommodates both maximum 1,024-character version IDs.

Photo inventories and signed checkpoints use a distinct digest context and an
explicit `UNUSED_DELIVERY_PHOTO` cohort, including when the journal is empty.
Default signature anchor, pending, inventory and checkpoint encodings remain
unchanged. The protection authority retains the exact photo bundle before and
after a worker's observation, and refuses a checkpoint from another cohort.

This supplies durable receipt/checkpoint primitives; it does not establish
storage provenance, authorize deletion or certify either object absent.
Existing signature purge, restore observation and recovery adapters reject
photo records before provider mutation. An original-only signature observation
cannot complete photo recovery.

The media package has separate `S3DeliveryPhotoPurger` and
`S3DeliveryPhotoRestoreVerifier` adapters. Their India-only
`DeliveryPhotoStorageBinding` binds two different versioned buckets, one
generation, the tenant owner prefix and separate uploader, processor and eraser
roles. Both buckets must return their exact owner, region, generation/kind tags
and deny policy. Suspended versioning, lifecycle/replication configuration,
unavailable provider protection and custom endpoints block execution.

The purge caller must hold current owner, retention and source locks throughout
the call. The adapter independently protects the exact PENDING receipt before
any provider mutation. It checks original and processed inventories, age,
retention and legal holds before placing either conditional empty barrier.
Both authenticated barriers must be current before deleting any numbered data
version or delete marker. Unexpected paths within the asset root, incomplete
inventories or writes not present in the plan block completion. Barriers remain
in storage; a proof binds both barrier IDs. Exact retries recover lost provider
responses. A previously VERIFIED retry refuses restored payloads.

The restore observer assumes a separate role, reads both buckets and requires
only the authenticated barriers to remain. It can return an observation for a
lost VERIFIED response but cannot append or publish it. That observation alone
does not admit a restored database. Owner storage provenance and upload routing,
the owner worker, photo restore quarantine/admission/recovery and real provider
acceptance remain separate work. These adapters are not wired into the installed
runtime and do not enable deletion of legacy photo storage.

### Bound photo upload and processing

Media22 adds immutable India namespace and per-upload provenance. The ordinary
upload and completion endpoints use `SetDeliveryPhotoStorage` when configured.
The original has a create-only, exact-checksum grant in its own bucket. Complete
pins the provider version and atomically queues processing. The worker reads that
version, scans its bytes, obtains an exact-source blur attestation over HTTPS,
decodes/re-encodes the image to strip metadata, scans the result and conditionally
creates the derivative in the second bucket. It retains the original.

One owner function seals both versions, updates READY revision3, completes the
upload and acknowledges the current processing lease atomically. A lost reply
recovers the exact result. Expired/stale leases cannot publish READY; a retry can
reuse an already authenticated immutable derivative. Rejected or expired uploads
retain their provenance. Legacy mutation and cleanup cannot bypass these records,
including under replica-mode triggers. An empty migration can roll back; a
provisioned namespace prevents rollback that would discard its history.

The runtime defaults off. With the `MEDIA_DELIVERY_PHOTO_` prefix configure:
`STORAGE_ENABLED=true`, `TENANT_ID`, `COUNTRY=IN`, `NAMESPACE_ID`, `AWS_PARTITION`,
`AWS_ACCOUNT_ID`, `AWS_REGION`, `ORIGINAL_BUCKET`, `PROCESSED_BUCKET`,
`UPLOAD_ROLE_ARN`, `PROCESSOR_ROLE_ARN`, `ERASURE_ROLE_ARN`, `SCANNER_URL`,
`SCANNER_TOKEN_FILE`, `PROCESSOR_URL` and `PROCESSOR_TOKEN_FILE`. Both buckets
must differ from legacy and signature storage. Scanner and processor URLs require
HTTPS and distinct private credential files. The provider binding must already
be registered by its provisioning authority; the runtime cannot register it.
Quiesce and drain a generation before replacing its per-process configuration.
Missing configuration for an existing binding never falls back to legacy upload
or processing. Historical READY metadata remains readable.

The byte processor receives the original image with `Content-Type`,
`X-Planext4u-Photo-Source-Sha256` and `X-Planext4u-Media-Purpose: DELIVERY_PHOTO`.
It returns image bytes and the exact source checksum, plus
`X-Planext4u-Photo-Processing-Version: private-v1` and
`X-Planext4u-Photo-Blur-Checked: true`. All images are bounded to 10 MiB and safe
decoded dimensions. Neither endpoint receives storage credentials or a work key.

The privacy assessment resolves original/processed and signature storage from
their immutable recorded namespaces. A photo namespace observation covers both
buckets. Missing or mismatched bindings produce unverified/unavailable results;
the legacy bucket cannot establish absence for a bound object. Provider IDs and
descriptors remain server-only. These observations grant no deletion authority.

Owner erasure-worker integration, photo restore admission/recovery, real
provider acceptance and protected release qualification remain required before
activating the new storage path. No local production storage flag is enabled by
this component.

### Signed inventory publication

Quiesce all writers before capturing or reconciling a checkpoint. Use a
separately controlled Ed25519 signing key that the journal worker cannot access.
`SealCheckpoint` creates the initial checkpoint when the independent authority
has no current head. `AdvanceCheckpoint` verifies the independently retained
predecessor against its expected reference, then requires the current mount to
preserve every prior record commitment. Keep the signed checkpoint and its
latest generation and digest in independently protected storage. Publish with
an atomic compare-and-set against the preceding reference. Repeating capture
against the same stable mount and predecessor yields the identical signed
checkpoint if an acknowledgement was lost.

During restore, obtain the expected latest reference and verification key from
that independent authority, then call `Reconcile` before trusting the mounted
journal. It checks the signature, exact latest reference, and complete record
graph, and returns assets sorted by ID with approvals sorted by policy revision.
The signed checkpoint carries only hashed file indexes and canonical record
digests. The reconciled inventory contains private metadata for the authorized
restore operator. Journal reconciliation does not prove database or provider
recovery.

The scan limit includes the mount identity, receipts, anchor and approval
records, and temporary files. The hard maximum is `MaxInventoryFiles`. An
over-limit, changed, incomplete, or corrupt directory cannot produce a
checkpoint. Canonical temporary files never contribute receipt evidence. After
an interrupted append leaves an anchor or approval without its pending receipt,
recover the exact append through the authorized worker before sealing a new
checkpoint.

## Local protection authority

On macOS and Linux, `CheckpointStore` can be the independent head authority.
Provision a separate, pre-existing private directory with
`ProvisionCheckpointStore` while the journal is quiesced. Keep the store
outside the journal and database restore sets. The store signs the journal ID,
descriptor and exact head reference. A cross-process lock serializes updates.
Each update preserves all prior commitments, writes and syncs a replacement
head, and reads the authenticated result back before acknowledging a receipt.
A missing head after provisioning makes the authority unavailable.

Run `ProtectionAuthority` in a process with the signer key and exclusive
checkpoint-directory write access. Give it read access to the independent
journal and its key. Mount the worker's side without the checkpoint directory
or signing key. Serve `NewProtectionHandler` over a private Unix socket with
bounded HTTP read and write deadlines. A dedicated socket group can admit a
separate worker account. Give the worker the distinct 32-byte request key and
the Ed25519 public key for `NewProtectionClient`. The client verifies a signed
acknowledgement tied to its fresh exact request before returning success.

The file-backed authority provides durable monotonic publication across its
process restarts. Its filesystem and access controls must independently
preserve the current head. A rollback of that protected store itself needs an
external trusted high-water mark or immutable backup. Authority
acknowledgements prove checkpoint inclusion. Provider access and owner
eligibility still use their own controls.

### Operator recovery of one pending verification

`RecoverVerifiedReceipt` requires a positive owner quarantine guard and a
fresh read-only provider observation for the exact latest PENDING receipt.
The guard holds the owner scope lock through the callback. Quiesce receipt
writers and keep the affected scope offline during recovery.

The independent authority retains a signed intent before appending VERIFIED.
The protected successor preserves every predecessor record and adds only
that exact VERIFIED commitment. The ordinary protection API pauses while the
current head has a durable recovery intent. A retry after interruption reuses
the same verification timestamp and acknowledges only the exact signed
successor. Reconcile that successor as a separate restore incident before
releasing the scope.

### Standalone operator command

Build with `go build ./cmd/media-erasure-checkpoint`. Run the command as the
separate checkpoint authority account. Configure these variables with the
`MEDIA_ERASURE_CHECKPOINT_` prefix.

| Variable suffix | Value |
| --- | --- |
| `JOURNAL_DIR` | Absolute path of the pre-existing private journal directory |
| `STORE_DIR` | Absolute path of the independently protected private checkpoint directory |
| `JOURNAL_ID` | Canonical journal UUID |
| `JOURNAL_COHORT` | Optional `UNUSED_DELIVERY_SIGNATURE` default; explicitly set `UNUSED_DELIVERY_PHOTO` for a separate photo journal |
| `JOURNAL_DESCRIPTOR_SHA256` | Lowercase SHA-256 of the reviewed journal descriptor |
| `JOURNAL_KEY_FILE` | Private mounted 32-byte binary journal key |
| `REQUEST_KEY_FILE` | Different private mounted 32-byte binary request key |
| `SIGNING_SEED_FILE` | Different private mounted 32-byte binary Ed25519 seed |
| `MAX_FILES` | Optional scan limit, defaulting to the package maximum |
| `SOCKET` | Absolute Unix socket path for `serve` |
| `SOCKET_MODE` | Optional `0600` default or `0660` for the dedicated worker group |

Use mode `0700` for both data directories. Keep all three key files outside
those directories, as regular files with mode `0400` or `0600`. The socket
parent must be owned by the authority and have mode `0700`, `0710` or
`0750`. For group access, assign the dedicated worker group to the authority
process and parent.

Run `media-erasure-checkpoint provision` explicitly for a new, quiesced
journal and protected store. Run `media-erasure-checkpoint serve` only after
provisioning. It refuses an occupied socket path and leaves previously
provisioned history intact. SIGINT and SIGTERM drain in-flight requests and
clean up the authority's socket. The socket can accept authenticated
protection requests once open. Restore readiness still requires reconciliation
against the independently retained latest head.

### Bound photo erasure owner worker (candidate schema364)

`media.NewBoundPhotoErasureWorker` holds the current India retention policy,
account eligibility, two independent administrators' managed permissions,
Fulfillment/Ordering/Commerce reference proofs, namespace and sealed upload
provenance through each bounded provider attempt. A separate physical-erasure
approval identifies the prior logical tombstone and both immutable provider
versions. Logical reservation alone does not authorize storage mutation.

The dedicated `planext4u_media_bound_photo_erasure_runtime` has function execution
only. PENDING must be included in the independent signed checkpoint before the
purger runs; VERIFIED must be protected before the owner commits completion.
Retries recheck current authority and reuse exact journal receipts. Revoked
assignments, changed evidence, legal holds, unexpected references, lease expiry
and unprotected receipts cannot complete the owner job. Redacted status remains
readable while execution is paused. Recorded original and processed images are
never routed through the signature-only journal or legacy object deletion.

This component does not activate a worker. The separate Admin action
`ERASE_BOUND_DELIVERY_PHOTO_VERSIONS` requires both the private-media parent and
`DATA_ERASURE_BOUND_DELIVERY_PHOTOS_ENABLED` (default off). Normal requests bind
the existing logical reservation and exact storage/delivery scope. Independent
current managed publishing authority and fresh MFA are checked before atomic
approval/audit/queue commit. The Admin form and Operations review preserve the
same request through uncertain replies. The redacted `bound-photo-jobs` status
route uses current managed read permission and remains readable while execution
is paused.

The follow-on schema365 component below adds owner quarantine/replay and Media
admission. Dedicated startup/provisioning, protected pending-receipt recovery and
live provider acceptance remain required before deployment. The installed laptop
release remains schema352 with erasure execution disabled.

### India photo restore quarantine (candidate schema365)

`media.LoadBoundPhotoRestorePlan` authenticates the complete photo journal against
its independent signed checkpoint and exact restore incident before producing a
private owner manifest. An empty signature checkpoint cannot be used for photo
admission. The manifest binds both immutable versions/checksums, the prior
logical reservation and exact order, customer, task and retained evidence IDs.

`media.BoundPhotoRestorer` durably quarantines before replay. It holds the source
owner and asset/provenance locks when restoring only a matching READY3 photo to
DELETED4; it preserves the recorded original/processed provenance and retained
used evidence. Missing mappings, provenance, source proof or current observations
remain quarantined. Provider checks use the separate read-only two-bucket
verifier. Release requires every latest receipt to be VERIFIED and every exact
bundle freshly observed absent. PENDING may restore a logical tombstone but
cannot release the namespace or authorize provider deletion.

`MEDIA_PHOTO_RESTORE_ADMISSION_CONFIG_FILE` supplies the Media service's separate
photo incident/checkpoint configuration. All required namespaces, including
paused execution and historical restore sessions, require the exact owner
release. Current read/upload routes recheck the independently mounted pin,
verification key and private checkpoint directory identity; rotation closes the
active routes. Database gates also protect processing, provenance, delivery
references and erasure dispatch. The dedicated photo scope fence and versioned
sentinel reject concurrent replay and snapshots that predate quarantine.

Assets in restore history are excluded from ordinary enqueue, claim and job
authorization, including leases captured by an older worker. They require the
separate pinned recovery path before another physical attempt. Current quarantine
also overrides the ordinary status of a completed historical job, without
rewriting its immutable completion receipt.

The owner library and Media admission are separate from an operational restore
command and erasure-worker startup. Protected recovery of unresolved PENDING
receipts, earlier incomplete upload states, operational provisioning, actual
provider acceptance and the paired laptop release still require completion.
No schema365 worker is installed or activated by this component.

### India photo receipt recovery

`ProtectionAuthority.RecoverPhotoVerifiedReceipt` has separate photo request,
quarantine and provider-observer interfaces. It recovers a lost VERIFIED receipt
only after read-only proof that both exact objects contain their authenticated
barriers and no other versions. The shared durable-intent implementation retains
the photo cohort, immutable anchor and all unrelated commitments. Existing
signature entry points remain signature-only, and legacy encoding is unchanged.

`media.BoundPhotoRecoveryQuarantine` holds a read-only transaction across the
current unreleased owner incident, exact inventory, sealed original/derived
provenance and matching logical tombstone. Each publication boundary rechecks
both the independent pin and the live database transaction. The
`media-erasure-restore recover-photo-pending` operator adds independent signing
credential and journal-key checks, lazy read-only provider discovery, durable
successor output and exact lost-reply retries. See its command runbook for
quiescence, dedicated-login, separate-credential and successor-adoption rules.

Recovery does not change the independent pin or release serving. An independently
authorized successor incident and fresh two-object provider reconciliation remain
required. A partial purge that still retains object versions cannot use this
read-only path; fresh governed physical-recovery authority and earlier unsealed
backup states remain separate work. Actual provider IAM/retention acceptance is
also separate from local PostgreSQL and synthetic-provider qualification.

### Fresh photo recovery journal transitions

The separate `PhotoPendingRecoveryRequest` and `PhotoPendingRecoveryGuard`
support an exact fresh approval while preserving the original photo anchor.
`RecoverPhotoPendingReceipt` reserves only the new approval and PENDING links;
`ReadProtectedPhotoPendingRecovery` authenticates both receipts without writing.
`RecoverPhotoReservedVerifiedReceipt` requires independent two-object proof and
keeps a completion fence. `AdoptPhotoVerifiedRecoveryCompletion` clears that
fence only under exact owner reconciliation of the independently adopted
successor. None of these operations moves the independent pin or releases
owner serving. Signature entry points remain signature-only.

The journal can recover interrupted intent, approval-index, PENDING and VERIFIED
writes, and lost acknowledgements, without replacing the original bundle or
unrelated commitments. Current owner approval/retention, lease and two-namespace
writer fences must be held by the caller. The fresh photo database reservation,
administrative action, physical provider broker and operator integration remain
separate pending work; these journal APIs alone confer no physical deletion
authority.

### Terminal photo verification

An independently protected terminal reservation binds the reviewed plan,
inventory, owner evidence and both approval issuers. After exact-version
erasure, the checkpoint signer seals a separate read-only observation of
both empty storage keys alongside the reservation. The head signature
commits to the original receipt digest and observed inventory. Verification
retries re-read storage and preserve the first sealed observation. The
mutation role is fenced after verification. Ordinary and staged restore
remain closed until terminal owner reconciliation and adoption are supported.
