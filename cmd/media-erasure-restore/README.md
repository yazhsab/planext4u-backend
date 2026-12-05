# Delivery signature restore rehearsal

Keep all serving and journal writers quiesced for the selected restore
incident. Mount the journal, independently protected checkpoint store,
trusted current restore pin, checkpoint public key and journal key from
their respective authorities. Store the pin outside both data roots and
retain the same restore UUID across retries. A different restore incident
requires its own UUID, even for the same checkpoint.

The operator writes the pin as a private canonical JSON file in this field
order. The checkpoint reference comes from the independent authority's
current protected head.

```json
{"restore_id":"<uuid>","scope":{"tenant_id":"<uuid>","country":"IN","namespace_id":"<uuid>","namespace_sha256":"<sha256>"},"journal_id":"<uuid>","journal_descriptor_sha256":"<sha256>","checkpoint":{"generation":1,"sha256":"<sha256>"}}
```

Use `MEDIA_ERASURE_RESTORE_` settings.

| Suffix | Value |
| --- | --- |
| `PIN_FILE` | Absolute path to the independent canonical restore pin |
| `JOURNAL_DIR` | Absolute path of the private receipt directory |
| `CHECKPOINT_DIR` | Absolute path of the independently protected checkpoint store |
| `JOURNAL_KEY_FILE` | Private 32-byte raw journal key |
| `CHECKPOINT_PUBLIC_KEY_FILE` | Private 32-byte raw Ed25519 public verification key |
| `MAX_FILES` | Optional inventory limit, defaulting to the journal's maximum |
| `DATABASE_NAME` | Exact disposable database name starting with `p4u_media_restore_` |
| `DATABASE_URL_FILE` | Private DSN file, for that loopback or Unix-socket database only |
| `PENDING_RECEIPT_SHA256` | Exact latest pending receipt digest for `observe-pending` and `recover-pending` |
| `RECOVERY_SIGNING_SEED_FILE` | Separate private 32-byte Ed25519 seed for `recover-pending` and `adopt-recovery` |

Run `go run ./cmd/media-erasure-restore preview` for aggregate validated
inventory counts. It makes no database or provider calls. Run
`go run ./cmd/media-erasure-restore reconcile` for the disposable Media16
owner rehearsal. Its connection must be able to assume
`planext4u_media_owner`. It durably opens quarantine before asking the
provider for proof. Latest pending receipts can only be tombstoned locally.
Release requires current read-only provider proof for every latest verified
receipt and an exact owner readiness check. Outputs contain counts and
checkpoint generation without receipt or object locators.

By default provider verification is disabled. To enable the separately
authorized read-only S3 verifier, set `PROVIDER_ENABLED=true` and configure
`PROVIDER_AWS_PARTITION`, `PROVIDER_AWS_ACCOUNT_ID`, `PROVIDER_AWS_REGION`,
`PROVIDER_BUCKET`, `PROVIDER_UPLOAD_ROLE_ARN`, `PROVIDER_WORKER_ROLE_ARN`,
`PROVIDER_READ_ROLE_ARN`, and `PROVIDER_BARRIER_SEAL_FILE`, with the same
prefix. The namespace descriptor must equal the pin. The reader role must be
different from the upload and worker roles. Give it independently configured
read-only AWS access and mount the 32–64-byte barrier seal separately. Provider
requests during `reconcile` begin after owner quarantine commits and cover
VERIFIED inventory entries.

When the dedicated bucket has the separately reviewed recovery policy, also
set `PROVIDER_RECOVERY_ROLE_ARN` to bind the expected bucket policy. Set
`PROVIDER_RECOVERY_WRITERS_FENCED=true` while the exact provider policy denies
ordinary upload and version deletion. The restore command still assumes only
`PROVIDER_READ_ROLE_ARN` for provider observation.

Run `go run ./cmd/media-erasure-restore observe-pending` against the exact
quarantined scratch incident to check one locally tombstoned pending receipt.
It holds the shared Media16 scope lock during the read, verifies the
independent pin before and after, and accepts a current authenticated empty
barrier only if it is the sole version at the exact key. A result of
`recoverable_pending: 1` describes an already-completed provider purge whose
journal response may have been lost. The command leaves the incident
quarantined and makes no provider, journal or database writes.

`recover-pending` is a staged operator rehearsal for the same exact receipt.
Keep ordinary journal writers quiesced across all scopes using that journal.
Keep the independent pin unchanged until the recovery command returns.
Mount the signing seed outside both data roots, separately from the journal
key, public verification key, restore pin, owner DSN and provider barrier
seal. The command verifies fresh read-only provider proof, durably retains
the exact signed intent, and protects only the matching VERIFIED receipt.
Rerun with the original pin after a lost command acknowledgement. It returns
the same successor checkpoint while the original incident stays quarantined.
The separate restore authority must retain the successor checkpoint in a new
pin with a new restore UUID. Run `reconcile` with that pin and verify a fresh
provider observation before considering a release. An intact original or
any additional version keeps recovery blocked.

An exact VERIFIED successor produced by retained-original recovery carries a
signed completion fence. Only the intended successor pin can drive `reconcile`
while that fence is held. After the owner reapplies the recovered tombstone
and records fresh provider reconciliation, run `adopt-recovery` with the
independently retained successor pin and signing credential. It holds the
owner scope lock and checks the exact receipt before adopting the checkpoint.
The checkpoint reference stays the same. Adoption can complete for one receipt
while other pending assets keep the scope quarantined. Ordinary worker and
Media startup still require the exact owner release. Keep serving and ordinary
journal writers quiesced through adoption.

## Recover a retained original

The Media18 sequence handles a quarantined asset with a protected reservation
whose original version still exists. Use the same independently retained source
pin, inventory, approved change and asset in all phases. Enable the sequence
with `MEDIA_ERASURE_RESTORE_ORIGINAL_RECOVERY_ENABLED=true` in the staged
operator process. Its database credential must belong to a dedicated login
with only the ability to set the Media18 recovery runtime role. Use a separate
database credential for `reconcile` and `adopt-recovery`.

| Additional suffix | Value |
| --- | --- |
| `RECOVERY_DATABASE_LOGIN_ROLE` | Exact login named in the staged database URL |
| `RECOVERY_ASSET_ID` | Approved asset UUID |
| `RECOVERY_LEASE_ID` | UUID for the current execution attempt |
| `RECOVERY_CHANGE_ID` | Approved `change-` followed by the change digest |
| `RECOVERY_INVENTORY_SHA256` | Exact approved source inventory digest |
| `RECOVERY_DRAIN_SECONDS` | Exact approved writer-drain duration |
| `RECOVERY_PENDING_CHECKPOINT_SHA256` | Digest returned by `prepare-original` |
| `PROVIDER_FENCE_SCOPE_FILE` | Absolute private output path for `describe-original` |
| `PROVIDER_FENCE_FILE` | Private independently signed proof for `erase-original` |
| `PROVIDER_FENCE_PUBLIC_KEY_FILE` | Private raw Ed25519 verification key from the independent issuer |
| `RECOVERY_SUCCESSOR_RESTORE_ID` | Fresh restore UUID for `verify-original` |

1. Run `prepare-original` with the journal signing seed mounted. It protects
   the exact PENDING successor. Reuse the original source pin and the returned
   checkpoint digest for the following phases.
2. Run `describe-original` with the exact fenced provider configuration. This
   phase takes neither the signing seed nor the barrier seal. It writes the scope to send to the independent
   writer-fence issuer. The issuer checks the provider policy, locks the
   configuration and observes the full drain before signing. Mount the signed
   proof and its distinct public key for the next phase.
3. Run `erase-original` without the signing seed. The broker requires the
   signed fence and a current database lease at dispatch. It authenticates an
   empty barrier and removes only the approved retained original version.
   The provider operation can resume after a lost acknowledgement.
4. Run `verify-original` with the signing seed and the independently operated
   read-only provider credential. It observes the sole authenticated barrier
   and protects the matching VERIFIED checkpoint. Repeat the command with the
   same successor UUID if its acknowledgement is lost.

The phases return exit code 3 on success because quarantine remains open.
Preserve the source pin throughout the sequence. If the execution lease
expires, use a new attempt UUID for the same approved reservation. Reissue
an expired writer-fence proof only after the independent issuer verifies the
scope and current conditions again. Keep the serving gate closed while the
separate restore authority pins the exact VERIFIED successor, reconciles and
adopts it. The dedicated AWS recovery role and its scoped protected bucket
require managed-provider acceptance before any live execution.

Exit code 0 means preview completed or the exact scratch incident passed its
owner release or adoption gate. Exit code 3 means quarantine remains. Keep the external
serving gate closed on either a quarantine or a failure. No command installs
or opens a serving gate.

## India photo restore commands

`preview-photo`, `reconcile-photo` and `recover-photo-pending` use a separate photo journal, the Media24
owner contract and the `MEDIA_PHOTO_RESTORE_` prefix. Existing signature commands
and their disposable-target restrictions are unchanged. Preview and reconciliation
cannot publish checkpoints. No photo restore command creates a new physical-erasure
approval or deletes bytes.

Set `PIN_FILE`, `JOURNAL_DIR`, `CHECKPOINT_DIR`, `JOURNAL_KEY_FILE`,
`CHECKPOINT_PUBLIC_KEY_FILE` and optional `MAX_FILES`. Use absolute paths;
independent directories use `0700`, regular key/pin files use `0400` or `0600`.
Keep the pin and all credentials outside both roots. The complete latest signed
checkpoint must belong to `UNUSED_DELIVERY_PHOTO`, including an empty inventory,
and to an exact `IN` namespace.

`preview-photo` emits only aggregate counts and needs no database or provider
configuration. It authenticates the complete protected inventory first.

For `reconcile-photo`, additionally set `DATABASE_URL_FILE`, `DATABASE_NAME` and
`DATABASE_LOGIN_ROLE` for the intended restored database. The name is checked
against both the parsed URL and the live connection. The command requires a
separate `LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION
NOBYPASSRLS` role with only a non-inheriting, non-admin, settable membership in
`planext4u_media_owner`. Give that login no direct Media table/function grants or
other memberships. The owner must remain a restricted non-login service owner
without memberships in other roles. URL role/session overrides are rejected.
Remote connections should use `sslmode=verify-full`. Every new connection
verifies those identities and all thirteen Media24 restore guards before use.
This owner credential belongs to the offline restore operator, never to the
ordinary Media service or photo erasure worker.

Without `PROVIDER_ENABLED=true`, reconciliation can reapply exact logical
`tombstone` transitions but leaves every nonempty scope quarantined. Pending
receipts cannot be released by this command. For read-only two-bucket proof set:

- `PROVIDER_ENABLED=true`, `AWS_PARTITION`, `AWS_ACCOUNT_ID`, `AWS_REGION`;
- `ORIGINAL_BUCKET`, `PROCESSED_BUCKET`, `UPLOAD_ROLE_ARN`,
  `PROCESSOR_ROLE_ARN`, `ERASURE_ROLE_ARN` matching the pinned storage descriptor;
- `READ_ROLE_ARN`, a fourth same-account role, separate from all three writers;
- `BARRIER_SEAL_FILE`, a separate private 32–64-byte raw seal outside both roots.

The command commits durable owner quarantine before AWS credential discovery,
STS or any provider observation. It lazily opens the existing read-only photo
adapter, which checks both dedicated namespaces and their exact retained
barriers. Missing provenance, incomplete inventories, stale proofs, changed
independent pins/keys/mounts and missing guards keep serving closed. Re-running
an exact incident is supported; an old approval or captured erasure lease is
never revived by reconciliation. Normal Media startup separately requires its
own authenticated admission configuration for every required namespace.

Exit `0` means preview succeeded or the exact restore incident was released.
Exit `3` means reconciliation retained quarantine, including a pending receipt
or unavailable current observation. Exit `1` means reconciliation was blocked or
its authority was unavailable; the attempt reports `BLOCKED`. This does not
revoke a previous immutable owner release. Keep serving fenced until release is
verified; independently issue a new incident when a previously released scope
needs a new durable quarantine.
Exit `2` means invalid configuration. Output contains aggregate status/counts;
private delivery/provider locators are not emitted. A released status proves the
scoped database/provider checks performed by this invocation, not an entire
product's production readiness.

### Recovering a completed purge with a lost receipt

Use `recover-photo-pending` only when the exact protected PENDING receipt's
original and processed versions have already been purged. Both objects must
contain only their authenticated retained barriers. Additional versions,
incomplete inventories or a retained object block recovery. This command never
finishes a partial provider deletion or reuses an old erasure approval.

First run `reconcile-photo` for the independently pinned incident. Its exact
logical tombstone must be reapplied while owner serving remains quarantined.
Quiesce all journal/checkpoint writers and independent pin writers for the
recovery window. Configure the same dedicated owner login and read-only provider
listed above, plus `PENDING_RECEIPT_SHA256` and `RECOVERY_SIGNING_SEED_FILE` under
`MEDIA_PHOTO_RESTORE_`. The seed is a separate private 32-byte Ed25519 seed whose
public key matches the independently protected checkpoint verifier. Keep it
outside both roots, separate from every other credential and barrier seal. The
ordinary worker must never receive it.

Recovery authenticates the signed predecessor and complete journal before
provider observation. It holds a read-only database transaction with the exact
latest unreleased incident, immutable photo bundle and local tombstone. A lost
database fence, changed incident pin, journal key, verifier, signing seed or mount
blocks publication. Only the one VERIFIED delta may enter the signed successor.
An exact already-written VERIFIED tail and a lost checkpoint/output reply can be
retried without changing the retained timestamp, proof or successor identity.
Signature-only recovery cannot process photo journals.

Exit `3` returns `QUARANTINED` and the durable successor reference. It does not
move the independent pin, release the owner or mark the ordinary erasure job
complete. Independently authorize a new restore incident with that exact
successor and a fresh restore ID; then run `reconcile-photo` again with fresh
read-only proof for both objects. Keep serving fenced until that separate owner
reconciliation reports release. Exit `1` reports an unavailable or blocked
attempt, including a lost output; retry the original exact command after checking
the incident. Exit `2` reports invalid configuration. No output includes private
delivery/provider locators.

`SERVICE_COMMAND=media-erasure-restore` builds an unprivileged operator container.
The separate checkpoint authority also has a `media-erasure-checkpoint` target.
Mount existing credentials and directories with their required ownership/modes;
keep checkpoint data read-only to the restore operator. Signing credentials
remain exclusively with the independent checkpoint authority.

### Fresh photo recovery provider library

`media.S3PhotoBundleRecoveryBroker` and the separate
`media.S3PhotoBundleRecoveryVerifier` implement the provider portion of fresh
India photo recovery. The staged commands below connect these adapters to the
separately approved Media25 owner lease. The installed
`recover-photo-pending` command remains read-only.

The provider configuration preserves the original `DeliveryPhotoStorageBinding`
fingerprint. `PhotoBundleRecoveryPolicyFingerprint` separately binds the exact
recovery policies of both buckets. `DeliveryPhotoRecoveryBucketPolicies` returns
explicit deny policies; it does not provision storage or grant role permissions.
During recovery those policies deny ordinary uploader, processor and erasure
writes. A separate role trusted only by the operated broker performs mutations;
the independently configured reader role must differ from all four writers.
Ordinary photo verifiers and workers continue to require ordinary policies and
must fail readiness while the recovery profile is installed.

Before invoking the broker, the operator must authenticate the original restore
pin, both exact protected receipts, current owner lease/approval/retention and
both provider writer fences. It must drain already admitted and ambiguous
requests. These fences must survive uncertain outcomes, process cancellation and
restart; a database lease is not proof of a provider writer fence. Hold the
independent journal, pin and configuration writers throughout the operation.

Both exact keys are inspected before any mutation. Holds, retention, unrelated
paths or versions, incomplete inventories, changed policies and invalid metadata
block execution. A conditional empty barrier replaces each exact approved
version before deletion begins. Each mutation uses its own assumed-role session,
restricted to one exact key and either its ETag or its approved version ID. Lost
PUT, DELETE and broker replies recover by re-observing authenticated barriers;
retries preserve the barriers and never delete an unapproved restored version.
Historical versions require the separate inventory approval described below.
The returned aggregate proof neither publishes VERIFIED nor releases
quarantine. Separate read-only verification, protected receipt publication,
independent successor adoption and owner reconciliation are still required.

The implementation follows AWS's [conditional-write policy rules](https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes-enforce.html)
and [Object Lock behavior](https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-lock.html).
SDK transport tests use synthetic responses. They do not prove actual IAM policy
enforcement, Object Lock deployment, role trust or production provider acceptance.

### Fresh approved India photo recovery

These staged commands require the three candidate migrations through schema370.
They do not migrate or activate a database. Set
`MEDIA_PHOTO_RESTORE_PHOTO_RECOVERY_ENABLED=true` only in the separately operated
process. The signature recovery flag does not enable photo recovery. The commands
use the photo prefix, independent source files and `p4u_media_restore_` disposable
target restrictions described above. All eight phases return `3` on success: no
phase installs a service or opens its external serving gate. Invalid configuration
returns `2`; an unavailable or changed authority returns `1`.

Through storage verification, use a dedicated restricted login named by
`RECOVERY_DATABASE_LOGIN_ROLE`, with only settable, non-inheriting membership in
`planext4u_media_bound_photo_restore_recovery_runtime`. It must have no direct
Media grants or other memberships. The source database must contain the exact
latest unreleased restore incident, logical tombstone, original/derived upload
provenance and current independently approved
`RECOVER_BOUND_DELIVERY_PHOTO_VERSIONS` reservation. These commands cannot create
or approve that action.

Set `RECOVERY_ASSET_ID`, `RECOVERY_CHANGE_ID`, `RECOVERY_INVENTORY_SHA256`,
`RECOVERY_DRAIN_SECONDS` and a fresh `RECOVERY_LEASE_ID`. Configure the existing
photo storage binding plus `RECOVERY_ROLE_ARN` and
`RECOVERY_WRITERS_FENCED=true`. The reader must be distinct from the upload,
processor, ordinary erasure and recovery writer roles.

1. `prepare-photo-recovery` requires the separate `RECOVERY_SIGNING_SEED_FILE`.
   It protects the exact approved PENDING receipt. An exact retry returns the
   same checkpoint without contacting the provider. Preserve the original pin.
2. `describe-photo-recovery` uses the returned
   `RECOVERY_PENDING_CHECKPOINT_SHA256` and writes `PROVIDER_FENCE_SCOPE_FILE`
   privately without provider calls. Mount neither the signer nor barrier seal.
   The independent issuer must verify both key commitments, all four writers,
   both recovery policies and the complete drain before signing a photo fence.
   To collect evidence for separate historical-version review, run
   `inspect-photo-recovery` after the fence is signed. Use the same protected
   PENDING checkpoint, owner lease, barrier seal, fence and independent reader
   credential as the existing provider phases. Leave the signing seed unset
   and set `PROVIDER_VERSION_INVENTORY_FILE` to an absolute output path outside
   the journal and checkpoint directories.

   Inspection requires two matching complete inventories of the exact
   original and processed keys. It checks the approved cutoff, version-specific
   retention and legal holds before writing an owner-only file. The file binds
   the fenced scope and the version IDs, timestamps and marker types. An
   authenticated current barrier is recorded separately from the candidates.
   The command returns `VERSION_INVENTORY_WRITTEN` and the file's SHA-256 digest
   without printing provider locators. An exact retry preserves the file;
   changed observations require a new output path. This is review evidence.
   It grants no deletion permission and does not change the restore checkpoint.
3. `erase-photo-recovery` requires `BARRIER_SEAL_FILE`, `PROVIDER_FENCE_FILE`
   and `PROVIDER_FENCE_PUBLIC_KEY_FILE`; the signing seed must be absent. It
   holds current database authority and checks the independent fence before
   provider discovery and each mutation. Exact retries recover lost provider
   acknowledgements. This phase rejects additional versions or markers.
4. For an inventory with additional versions, run `erase-history-photo-recovery`
   instead. It also requires `MEDIA_PHOTO_RESTORE_HISTORICAL_RECOVERY_ENABLED=true`,
   the exact inspected file at `PROVIDER_VERSION_INVENTORY_FILE`, the signed
   review at `HISTORICAL_APPROVAL_FILE` and the independently provisioned raw
   Ed25519 public key at `HISTORICAL_APPROVAL_PUBLIC_KEY_FILE`. These must be
   private, absolute, non-aliasing paths. Keep the signing seed absent.

   The reviewer reads the private inventory, checks the exact fenced scope and
   cutoff, and signs `mediawriterfence.PhotoHistoryApproval.SigningBytes()`
   with a dedicated key. The canonical approval binds its UUID, exact
   `PhotoScope`, inventory file SHA-256 and UTC issue and expiry times.
   It must be issued after owner authorization and expire within five minutes.
   Store the canonical `PhotoHistoryEnvelope` JSON with a lowercase
   hexadecimal signature. Keep the review signer and writer-fence issuer
   separate from each other and from the checkpoint, journal and barrier keys.

   The broker rechecks both inventories and each payload's retention and
   legal hold before dispatch. It writes both authenticated barriers before
   deleting any exact version and deletes reviewed markers after all reviewed
   payloads. It rejects new versions, changed entries and replaced barriers.
   After both barriers are current, retries can skip already absent approved
   versions. Keep the exact inventory, approval and writer fence for retries
   while they remain valid. Successful output contains
   `HISTORICAL_VERSIONS_ERASED`, the inventory digest and an aggregate proof
   digest. Retain the signed review separately from the protected journal.
5. `verify-photo-recovery` requires the separate signer, barrier seal and
   independently operated read-only provider credential. Set
   `RECOVERY_SUCCESSOR_RESTORE_ID` to a fresh incident UUID. The command observes
   both barriers and protects the exact VERIFIED successor with a completion
   fence. Retries use the same UUID and re-observe storage while retaining the
   original signed proof and successor checkpoint.

The independent restore authority must then mount that exact successor in a
new pin. Keep serving and ordinary journal writers quiesced. The final phases
use a different `DATABASE_LOGIN_ROLE` with only the restricted Media owner
membership described for `reconcile-photo`, and that login's separate DSN.

6. `reconcile-photo-recovery` accepts only the exact staged successor. Do not
   mount the signing seed. It durably opens the new owner incident, reapplies
   the exact tombstone and obtains fresh read-only proof under the recovery
   storage policy. `OWNER_RECONCILED` describes owner reconciliation; the
   independent journal completion fence still prevents ordinary admission.
7. `adopt-photo-recovery` requires the independent signing seed and no provider
   credential. It holds a read-only owner transaction and exact asset fence,
   checks current reconciliation, complete provenance and the latest incident,
   then adopts the exact completion checkpoint. An exact retry is supported.
   `ADOPTED` does not certify unrelated assets or the platform's readiness.

Ordinary admission continues to require both the independently adopted journal
head and the current owner release. A blocked reservation status in Admin is
not a certificate of the latest restore's serving state. Restoring ordinary
bucket policies, credentials and admission configuration requires separate
operational acceptance. Live provider enforcement, independently provisioned
reviewer trust and erasure for earlier unsealed restore cohorts remain open.

### Inspect closed, unsealed India photo grants

`describe-terminal-photo` and `inspect-terminal-photo` collect evidence for
terminal bound grants in a disposable owner database. Both require the
separate `MEDIA_PHOTO_RESTORE_TERMINAL_INSPECTION_ENABLED=true` opt-in,
the existing independent photo pin for the grant's recorded storage generation
and the restricted Media owner login described for `reconcile-photo`.
Leave the checkpoint signing seed and the barrier seal unmounted.

Set `TERMINAL_ASSET_ID`, `TERMINAL_POLICY_REVISION`,
`TERMINAL_POLICY_EVIDENCE_ID`, `TERMINAL_CATALOG_SHA256`,
`TERMINAL_CUTOFF_AT` as a canonical UTC RFC3339 timestamp, and
`TERMINAL_DRAIN_SECONDS`. The owner locks and checks the exact closed
provenance and upload session. If processing started, it also requires
the exact completed job and no lease. The current account deletion and
retention decision must admit the fixed cutoff, and grant expiry and
closure must both precede the cutoff and writer drain window.

Use the existing fenced two-bucket configuration and independent reader.
Run `describe-terminal-photo` to write `PROVIDER_FENCE_SCOPE_FILE` without
provider calls. The scope binds the exact grant and retention request, the
independently pinned checkpoint, both key hashes, the two bucket policies
and all four writers. The independent issuer verifies both buckets, drains
all admitted requests after grant expiry and closure, and signs
`mediawriterfence.TerminalPhotoAttestation.SigningBytes()`. Store the
canonical `TerminalPhotoEnvelope` with a lowercase hexadecimal signature.
Use `PROVIDER_FENCE_FILE` and `PROVIDER_FENCE_PUBLIC_KEY_FILE` for inspection.

`inspect-terminal-photo` takes two matching complete observations of both
keys and writes `PROVIDER_VERSION_INVENTORY_FILE` privately. It reports the
current version, historical versions and delete markers, including an
unsealed derivative left by a lost processor reply. Provider retention,
legal holds, unfamiliar descendant keys, ambiguous listings and protected
barriers stop publication. Exact retries return the same inventory digest.
For an inventory with cross-owner reference proof, set
`MEDIA_PHOTO_RESTORE_TERMINAL_REFERENCE_PROOF_ENABLED=true` on both commands
and issue a new independent fence for the scope from `describe-terminal-photo`.
The scope binds the reference proof version into the terminal evidence digest.
Fulfillment checks tasks, replay records and delivery synchronization history.
Ordering checks typed proofs, order and shipment snapshots and replay records.
Commerce checks checkout replays, and Booking checks service completion evidence
and replays. Candidate IDs are checked across all tenants and countries. Missing
write fences, ambiguous retained locators and conflicting writers stop the proof
before storage is opened. The owner checks run again during provider reads and
immediately before publishing `P4U_TERMINAL_PHOTO_INVENTORY_V2`.

With the reference option omitted, the operator writes an inspection-only
`P4U_TERMINAL_PHOTO_INVENTORY_V1`. Both commands return `3` after evidence
publication and print aggregate status and, for an inventory, its digest.
### Plan erasure for a reviewed terminal photo inventory

Run `plan-terminal-photo-erasure` with the same owner scope, reference proof
and independent writer fence used for the V2 inventory. Set
`MEDIA_PHOTO_RESTORE_TERMINAL_ERASURE_PLAN_ENABLED=true` in addition to the
inspection and reference-proof options. Mount the unchanged inventory at
`PROVIDER_VERSION_INVENTORY_FILE`. Keep the signing seed and barrier seal
unmounted.

A separate reviewer checks the exact inventory and signed writer fence.
The reviewer signs
`mediawriterfence.TerminalPhotoErasureApproval.SigningBytes()` after the fence
is issued. The canonical `TerminalPhotoErasureEnvelope` binds the UUID,
scope, hashes of the canonical inventory and fence files, and UTC issue
and expiry times. Approval expires within five minutes and no later than the
writer fence. Use a lowercase hexadecimal signature. Mount the signed file
at `TERMINAL_ERASURE_APPROVAL_FILE` and its independently provisioned raw
Ed25519 public key at `TERMINAL_ERASURE_APPROVAL_PUBLIC_KEY_FILE`. The
reviewer key must be distinct from the writer-fence, checkpoint and journal
keys. Follow the photo prefix and private file restrictions above.

The command checks current owner evidence and both signatures before it
opens the independent reader. It checks them again during both provider
observations. The live versions, marker states, timestamps and current
ETags must reproduce the reviewed V2 inventory byte for byte.
Set `TERMINAL_ERASURE_PLAN_FILE` to a separate absolute path outside the
journal and checkpoint directories. Success returns
`TERMINAL_ERASURE_PLAN_WRITTEN`, the reviewed inventory digest and the plan
digest. The plan binds both approvals and records per-key counts.
An exact retry preserves the report. A new fence requires a new review and
output path. Retain the original signed files with the private plan.

The planner uses only the read-only provider role.

### Reserve and execute a reviewed terminal photo erasure

Keep execution disabled while qualifying terminal restore reconciliation
and the actual storage provider. Use only disposable data until those gates
pass. The executor implements two phases under
`MEDIA_PHOTO_RESTORE_TERMINAL_ERASURE_EXECUTION_ENABLED=true`. Both also
require the inspection and reference-proof opt-ins, the unchanged V2 inventory
and plan, the current owner database, a fresh writer fence, and a fresh
independent inventory review. All variable names below use the
`MEDIA_PHOTO_RESTORE_` prefix.

1. Run `reserve-terminal-photo-erasure` on the independent checkpoint
   signer host. Use `RECOVERY_SIGNING_SEED_FILE` for the same Ed25519 authority
   that signed the protected photo checkpoint. Use the approvals recorded by
   the planner for the first reservation. The signer seals the exact plan,
   inventory, owner evidence and both issuer public keys into the protected
   head. This phase makes zero provider requests. The signer host needs no
   provider credentials. Success returns `TERMINAL_ERASURE_RESERVED`.
2. Run `erase-terminal-photo` on the storage executor. Set
   `TERMINAL_ERASURE_RECEIPT_FILE` to an absolute path in a private writable
   directory outside the protected store and journal. Leave the checkpoint
   signing seed and barrier secret unmounted. The executor rechecks the signed
   reservation and owner policy before credential discovery. Separate scoped
   sessions list both keys and delete one exact version at a time. Both
   payload sets are removed before any reviewed delete marker. Retention, legal
   holds, unknown versions, changed metadata and inconsistent listings stop
   execution.

If a deletion reply is lost, retain the original reviewed inventory and plan.
Run the executor again with that exact reservation. If the approvals expire,
obtain a fresh writer fence and review of the same inventory using the two
issuer keys bound by the reservation. The executor recognizes only a contiguous
prefix of already-absent versions and confirms both keys are empty before it
writes the private receipt. The receipt remains byte-for-byte stable on a
successful exact retry. An existing receipt still requires fresh observations.

Both commands return `3` on success. Execution reports
`TERMINAL_VERSIONS_ERASED_RESTORE_FENCED` and writes the private execution
receipt.

### Verify terminal photo erasure independently

Run `verify-terminal-photo-erasure` with
`MEDIA_PHOTO_RESTORE_TERMINAL_ERASURE_VERIFICATION_ENABLED=true`. Use the
same V2 inventory, plan, receipt and restore pin, and a current writer
fence and review from the issuer keys sealed by the reservation. Mount the
checkpoint seed only on the independent verifier host. The host's provider
identity needs access to assume only the read role. The verifier opens that
role after authenticating the reserved head, receipt, signing key and owner
evidence.

The verifier requires two complete, matching observations with both keys empty.
It checks the owner, signed fence, reviewed files and original receipt again
before signing the observation into the checkpoint head. The exact retry
observes storage again and preserves the signed first observation. Further
deletion attempts are rejected before provider access.

Success returns `3` and `TERMINAL_ERASURE_VERIFIED_RESTORE_FENCED` with a
digest of the sealed verification. Protected restore stays fenced pending
owner reconciliation and adoption.

### Reconcile terminal erasure on a restored database

Use `reconcile-terminal-photo-erasure` with
`MEDIA_PHOTO_RESTORE_TERMINAL_ERASURE_RECONCILIATION_ENABLED=true`. Use a
disposable restored database with Media migration 27 and a dedicated
Media owner login. Mount the exact independently protected pin, checkpoint
key and journal, plus the original `PROVIDER_VERSION_INVENTORY_FILE` and
`TERMINAL_ERASURE_RECEIPT_FILE`. This phase needs no signing seed
or storage credentials.

Reconciliation authenticates the checkpoint-sealed verification and rechecks
the recorded asset, owner, closed grant, retention decision and cross-owner
references under the restore scope lock. It writes one immutable receipt to
the restored database. An exact retry preserves the same row and proof.
An older backup with a still-open grant, a conflicting receipt or a changed
sealed verification stays fenced. Media requires independent admission for
namespaces with terminal reconciliation history.

Success returns `3` and
`TERMINAL_ERASURE_OWNER_RECONCILED_RESTORE_FENCED`. The current checkpoint
remains fenced until the independent signer adopts a successor carrying
this proof.

### Adopt the verified terminal successor

Use `adopt-terminal-photo-erasure` with Media migration 28 applied on the
disposable restored owner and the same private evidence, database login and
original pin from reconciliation. Set these additional
`MEDIA_PHOTO_RESTORE_` variables on the independent signing host.

| Variable | Value |
| --- | --- |
| `TERMINAL_ERASURE_ADOPTION_ENABLED` | `true` |
| `RECOVERY_SIGNING_SEED_FILE` | Private independent checkpoint seed matching the mounted verifier |
| `RECOVERY_SUCCESSOR_RESTORE_ID` | Fresh canonical UUID for this restore incident |
| `TERMINAL_SUCCESSOR_PIN_FILE` | Absolute private output path outside both protected mounts |

The signer checks the exact closed owner grant and the entire scoped set of
immutable receipts while the owner scope is locked. It archives its signed
adoption and advances the protected checkpoint. That successor and later
checkpoints carry each terminal receipt commitment. Adoption needs only
the sealed proof and restored owner state. The command finishes with exit
code `3` and `TERMINAL_ERASURE_SUCCESSOR_PIN_PUBLISHED`.

Keep the original inputs for recovery. If the output is lost, retry with
the same restore UUID and owner. The protected archive reproduces the exact
successor pin and private file publication preserves any existing contents.
The file is ready for the independent restore authority to review and mount.
The earlier pin and a substituted UUID fail authentication at this successor
generation.

Mount the successor independently and run `reconcile-photo` against the
matching restored owner. Wait for `RELEASED` and exit code `0`. If the
scope also contains earlier journal entries, the ordinary restore rules
still require their current provider verification. A terminal-only scope
releases with the signed receipt set and zero replay items. Configure
`MEDIA_PHOTO_RESTORE_ADMISSION_CONFIG_FILE` to point to the independently
mounted successor and check Media readiness. A backup without a matching
receipt, a stale pin, or an unreleased owner remains fenced.

The PostgreSQL integration uses a synthetic storage fixture and disposable
owner copies. To include executable startup on the laptop, supply
`TERMINAL_PHOTO_MEDIA_BINARY` and `TERMINAL_PHOTO_MEDIA_RUNTIME_FILE` when
running `TestPostgresTerminalPhotoInspection`. The fixture uses the
validated development profile with a disposable database, loopback HTTP,
and local storage and scanning endpoints.

### Replay adopted terminal proof into an earlier owner backup

Apply Media migration 29 to the isolated restore. Use
`replay-terminal-photo-erasure` with
`MEDIA_PHOTO_RESTORE_TERMINAL_ERASURE_REPLAY_ENABLED=true`. In `PIN_FILE`,
mount the **current independently adopted pin**. Use the original
`TERMINAL_ERASURE_RECEIPT_FILE` and `PROVIDER_VERSION_INVENTORY_FILE` for the
asset, plus the restricted Media owner login for the disposable database.
This phase uses the public verifier and the protected adoption archive.

Replay matches the exact recorded binding, grant, upload session and
revision. A before-expiry upload backup can recover its original terminal
closure. A queued scan backup must also contain the archived original
version and matching processing job. When the backup predates queueing,
replay reconstructs the exact archived queue metadata and closes the job in
the same transaction. An active lease, a changed lifecycle,
a current hold or any retained delivery reference prevents the transaction.
Replay keeps the original close time and separately records when it was
reapplied. It preserves the restored processing attempt count.

Receipt insertion and owner replay commit in one transaction. An exact
retry returns the same proof with exit code `3` and
`TERMINAL_ERASURE_REPLAYED_OWNER_RELEASE_REQUIRED`. Run replay for each
missing receipt in the adopted scope. Then run `reconcile-photo` with the
same current pin and wait for `RELEASED`. Media admission checks the whole
signed receipt set. The operator needs no storage credentials or signing seed.

Earlier rows whose storage generation was never recorded require independent
provenance before they can enter this workflow.

### Inspect storage provenance for a photo issued before binding

Use the legacy inspection commands for India delivery-photo records that
closed as expired, rejected, or deleted without a recorded storage binding.
The commands require a disposable restore on a restricted Media owner login,
a published account-erasure policy and an effective deletion request. Current
holds, incomplete processing, changed owner facts and existing delivery
references block inspection. The checks include historical references from
Fulfillment, Ordering, Commerce, and Booking.

Mount an independent restore pin for the archived legacy generation. The
pin's namespace digest is the fingerprint from
`media.LegacyPhotoStorageBinding.Fingerprint`. The descriptor identifies one
historical S3 general-purpose bucket and its dedicated inspection role. The
archived deployment evidence must cover the asset's entire storage history,
including any copies, aliases, migrations and writer changes. If the archive
cannot establish a single complete bucket history for this grant, keep the
record out of this workflow.

Use the common restore paths and database login. Set these additional
`MEDIA_PHOTO_RESTORE_` variables.

| Variable | Value |
| --- | --- |
| `LEGACY_PHOTO_PROVENANCE_ENABLED` | `true` |
| `TERMINAL_ASSET_ID`, `TERMINAL_POLICY_EVIDENCE_ID` | Exact canonical UUIDs |
| `TERMINAL_CATALOG_SHA256`, `TERMINAL_POLICY_REVISION` | Current published policy evidence |
| `TERMINAL_CUTOFF_AT`, `TERMINAL_DRAIN_SECONDS` | Canonical UTC RFC3339 cutoff and writer drain seconds |
| `LEGACY_STORAGE_BINDING_FILE` | Private canonical JSON for `LegacyPhotoStorageBinding` |
| `LEGACY_STORAGE_ARCHIVE_FILE` | Private historical deployment evidence reviewed by the independent issuer |
| `LEGACY_PROVENANCE_OUTPUT_FILE` | Separate private output path outside both protected mounts |
| `LEGACY_PROVENANCE_FILE`, `LEGACY_PROVENANCE_PUBLIC_KEY_FILE` | Canonical signed evidence and raw Ed25519 public key for inspection only |

First run `describe-legacy-terminal-photo`. It returns exit code `3` and
`LEGACY_TERMINAL_SCOPE_WRITTEN` without contacting AWS. Give the private
review output and archive to the independent issuer. The issuer confirms
complete historical coverage, drains prior writers, and locks storage
configuration. It signs the exact scope using
`mediawriterfence.LegacyTerminalPhotoAttestation.SigningBytes` and publishes
the private canonical envelope and signature. Keep the issuer key separate
from both journal keys. Neither phase accepts a signing seed or barrier key.

Then run `inspect-legacy-terminal-photo`. Use a separate output path.
The operator verifies the signature, archive bytes, protected checkpoint and
held owner evidence before resolving AWS credentials. It verifies the assumed
role account and ARN, then checks the expected bucket owner, region and
versioning. The reader makes two complete, matching metadata inventories.
It records exact version IDs and delete markers, including an unnumbered
`null` version if present. The reader accepts the canonical grant root and
the exact processed child if supported by the recorded job. Unknown children,
invalid cursors, changed inventories and versions newer than the cutoff
block publication.

The command returns exit code `3` with `LEGACY_TERMINAL_PROVENANCE_WRITTEN`
and the private report digest. Exact retries with the same live authority
preserve the report. Recheck the archive and rerun the inspection under a
fresh signature if its authority expires. Keep the report and all historical
inputs private. The report is read-only evidence for a later independently
approved erasure operation. It does not alter the owner, journal, or object
storage and does not confer deletion authority.

### Plan exact legacy version erasure

Run `plan-legacy-terminal-photo-erasure` after successful inspection, while
the signed writer fence is current. In addition to the inspection settings,
set `MEDIA_PHOTO_RESTORE_LEGACY_PHOTO_ERASURE_PLANNING_ENABLED=true` and
`MEDIA_PHOTO_RESTORE_LEGACY_PROVENANCE_INPUT_FILE` to the canonical private
inspection report. Set `MEDIA_PHOTO_RESTORE_LEGACY_ERASURE_ROLE_ARN` to the
separate same-account role intended for exact version deletion. Choose a new
`MEDIA_PHOTO_RESTORE_LEGACY_PROVENANCE_OUTPUT_FILE` for the private plan.

The operator rechecks owner authority and the archived evidence, then compares
two fresh provider inventories to the inspection. It returns exit code `3`
with `LEGACY_TERMINAL_ERASURE_PLAN_WRITTEN`, the provenance digest, and the
plan digest. The plan includes counts, the exact inventory digest and the
proposed role. Planning uses the inspection role. It obtains no deletion
credentials or checkpoint signing seed.

### Execute and verify the approved legacy version plan

Use Media schema 30 or later on the restricted disposable owner database.
Supply the common restore inputs and the following private files through
the `MEDIA_PHOTO_RESTORE_` prefix.

| Setting | Input |
| --- | --- |
| `LEGACY_PROVENANCE_INPUT_FILE` | Canonical report used to create the plan |
| `LEGACY_ERASURE_PLAN_FILE` | Exact canonical plan |
| `LEGACY_STORAGE_ARCHIVE_FILE` | Deployment archive committed by the plan |
| `LEGACY_PROVENANCE_FILE`, `LEGACY_PROVENANCE_PUBLIC_KEY_FILE` | Current writer fence and independent issuer key |
| `LEGACY_ERASURE_APPROVAL_FILE`, `LEGACY_ERASURE_APPROVAL_PUBLIC_KEY_FILE` | Canonical approval and independent reviewer key |

The approval signs the exact plan and current writer-fence digests using
`mediawriterfence.LegacyTerminalPhotoErasureApproval.SigningBytes`. Use a
reviewer key distinct from the writer-fence issuer and checkpoint authority.
Verify the complete historical storage archive and writer drain before
authorizing a production operation.

1. With `MEDIA_PHOTO_RESTORE_LEGACY_TERMINAL_ERASURE_EXECUTION_ENABLED=true`,
   run `reserve-legacy-terminal-photo-erasure` with the separately mounted
   `MEDIA_PHOTO_RESTORE_RECOVERY_SIGNING_SEED_FILE`. Leave the receipt path
   unset. A first reservation requires the current writer fence to match
   the one embedded in the plan's provenance. Reservation checks the owner
   and checkpoint without initializing AWS. It returns
   `LEGACY_TERMINAL_ERASURE_RESERVED`.
2. Under the same execution flag, run `erase-legacy-terminal-photo` and
   set `MEDIA_PHOTO_RESTORE_TERMINAL_ERASURE_RECEIPT_FILE` to the dedicated
   private destination. Remove the signing seed from the executor's
   environment and mounts. AWS retention and legal-hold metadata are checked
   before mutation. Each delete session permits the approved key and version,
   without governance bypass. Payload versions precede their delete markers.
   MFA Delete buckets require a separate procedure.
3. With `MEDIA_PHOTO_RESTORE_LEGACY_TERMINAL_ERASURE_VERIFICATION_ENABLED=true`,
   run `verify-legacy-terminal-photo-erasure` as the checkpoint authority
   with the signing seed and exact receipt. Use AWS credentials that can
   assume only the inspection role. Verification seals an empty version
   inventory as `LEGACY_TERMINAL_ERASURE_VERIFIED_RESTORE_FENCED`.

The three completed phases return exit code `3`. Erasure returns
`LEGACY_TERMINAL_VERSIONS_ERASED_RESTORE_FENCED` and publishes the exact
receipt only after observing the approved versions gone. If a reply is
lost, repeat the same command and receipt destination. The observed
inventory must represent an exact prefix of approved deletions. When
authority expires after reservation, renew the live fence and reviewer
approval with the same keys and original plan and provenance. Verification
retains the first sealed observation on exact retries. Use the receipt
recovery sequence below to release the restored owner.

### Preserve a verified legacy deletion through a restore

Use Media schema 30 or later. These commands work from an existing sealed
absence observation. They require the private canonical provenance, the
erasure plan, and the exact deletion receipt. Set the common restore inputs
and `MEDIA_PHOTO_RESTORE_LEGACY_PROVENANCE_INPUT_FILE`,
`MEDIA_PHOTO_RESTORE_LEGACY_ERASURE_PLAN_FILE`, and
`MEDIA_PHOTO_RESTORE_TERMINAL_ERASURE_RECEIPT_FILE`.

1. `reconcile-legacy-terminal-photo-erasure` with
   `MEDIA_PHOTO_RESTORE_LEGACY_TERMINAL_ERASURE_RECONCILIATION_ENABLED=true`
   records the immutable receipt only when the restored owner holds the
   exact terminal facts and current retention and reference checks pass.
2. `adopt-legacy-terminal-photo-erasure` with
   `MEDIA_PHOTO_RESTORE_LEGACY_TERMINAL_ERASURE_ADOPTION_ENABLED=true`
   commits the complete owner receipt set to the independently signed
   successor. Supply the same signing seed, new restore ID, and output pin
   settings used for bound terminal adoption.
3. `replay-legacy-terminal-photo-erasure` with
   `MEDIA_PHOTO_RESTORE_LEGACY_TERMINAL_ERASURE_REPLAY_ENABLED=true` and the
   current adopted pin reapplies the verified receipt to a subsequent restore.
   Pending-scan predecessors require the original upload and exact job
   creation facts with no active lease. Replay restores the archived job
   schedule when the approved provenance includes it. For a backup with the
   original pending upload and no job, the approved archive can restore the
   exact upload completion and recreate the already-completed job in the same
   transaction as the terminal closure and immutable receipt. The archive must
   bind the recorded `completed_job.next_attempt_at` alongside the job creation,
   attempts and completion times. An unexpected upload completion, processing
   source, job or later owner update blocks replay. A pending upload can also
   be closed when the archived closure contains no upload completion or job.
4. Run `reconcile-photo` with the current successor pin to release the
   restored owner. Media requires the complete signed receipt set and owner
   release before admitting the pin.

Each legacy restore command returns exit code `3` for its completed phase.
The database recovery commands require no S3 credentials. Existing signed
archives without a recorded job schedule retain their original evidence digests
and can still replay a matching pending-scan backup. Reconstructing a missing
job requires the schedule in the originally approved provenance. Use a new
signed capture while the exact closed owner evidence is available. The full
operator workflow is tested against disposable PostgreSQL and simulated S3 and
STS. Qualify the actual historical storage and its roles before production
activation.
