# India delivery photo erasure worker

Build with `go build ./cmd/media-bound-photo-erasure`. This separate operator
supports `check` and `run`. It is disabled unless
`MEDIA_BOUND_PHOTO_ERASURE_ENABLED=true`; disabling it needs no mounts or
credentials. It handles only bound India photo bundles, never legacy photos or
signature journals.

Use the `MEDIA_BOUND_PHOTO_ERASURE_` prefix for these settings.

| Suffix | Value |
| --- | --- |
| `PIN_FILE` | Independent private current photo restore pin |
| `JOURNAL_DIR` | Absolute `0700` encrypted photo journal directory |
| `CHECKPOINT_DIR` | Separate absolute `0700` independent checkpoint store, read-only to this worker |
| `JOURNAL_KEY_FILE` | Separate private 32-byte raw journal key |
| `CHECKPOINT_PUBLIC_KEY_FILE` | Private 32-byte raw Ed25519 verification key |
| `CHECKPOINT_REQUEST_KEY_FILE` | Separate private 32-byte protection request key |
| `CHECKPOINT_SOCKET` | Independent authority's absolute `0600` or `0660` Unix socket |
| `DATABASE_LOGIN_ROLE` | Dedicated PostgreSQL login described below |
| `DATABASE_URL_FILE` | Private PostgreSQL URL for that exact login; use `sslmode=verify-full` for remote deployment |
| `AWS_PARTITION`, `AWS_ACCOUNT_ID`, `AWS_REGION` | Exact recorded provider scope; the India example uses `aws` / `ap-south-1` |
| `ORIGINAL_BUCKET`, `PROCESSED_BUCKET` | Different dedicated versioned buckets |
| `UPLOAD_ROLE_ARN`, `PROCESSOR_ROLE_ARN`, `ERASURE_ROLE_ARN` | Three separate IAM roles in that account, all bound by the descriptor |
| `BARRIER_SEAL_FILE` | Separate private 32–64-byte raw seal |
| `DRAIN_SECONDS` | Required canonical integer, 1–86,400, matching the verified upload drain |
| `INTERVAL_SECONDS` | Canonical integer, 1–300; defaults to 5 |
| `MAX_FILES` | Positive bounded inventory limit; defaults to the journal package maximum |

Credential files use `0400` or `0600`, are distinct, and stay outside both
journal roots. Do not give the worker the checkpoint signing key or checkpoint
write access. Deriving the verification key from a reused journal/request/seal
seed is also rejected. The authority's socket protocol protects exact PENDING
and VERIFIED receipts before storage mutation and database completion.

Provision the database login with `LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE
NOCREATEDB NOREPLICATION NOBYPASSRLS` and exactly one membership in
`planext4u_media_bound_photo_erasure_runtime`, with `INHERIT FALSE`, `SET TRUE`
and no admin option. The group stays `NOLOGIN NOINHERIT`. Give the login no
ordinary Media membership, direct table grants, owner role, or extra callable
Media functions. The command verifies these properties on every connection.
Its URL cannot override the role, session authorization or database user.

Before starting:

1. Install the complete paired schema365 release and configure normal Media's
   `MEDIA_PHOTO_RESTORE_ADMISSION_CONFIG_FILE`. Register the exact storage
   descriptor in Media22 and its separate journal namespace in Media23 using
   the provisioning owner. No running worker can register or change them.
2. Provision both buckets, immutable upload/processor permissions, exact deny
   policies, generation/kind tags, versioning and retention/hold controls.
   `DeliveryPhotoBucketPolicies` generates the required deny policies. No custom
   endpoint, lifecycle rule, replication or suspended versioning is accepted.
3. Provision the independent authority with `media-erasure-checkpoint provision`
   and `MEDIA_ERASURE_CHECKPOINT_JOURNAL_COHORT=UNUSED_DELIVERY_PHOTO`. Run its
   separate `serve` process. Use its complete existing configuration contract;
   this worker never provisions its own checkpoint authority.
4. Independently provision the exact current incident pin and run
   `media-erasure-restore reconcile-photo` against the intended owner database.
   Both an initial empty inventory and a restored inventory require exact
   owner release before this worker can start.
5. Run `media-bound-photo-erasure check`. This checks the complete photo journal,
   independent head, exact binding, narrow login and released owner incident
   without discovering AWS credentials or contacting storage. It does not prove
   a protection-daemon response or live IAM/storage readiness.
6. Run `media-bound-photo-erasure run`. It repeats those gates, then initializes
   the real S3 adapter and checks provider fences before claiming work. The
   separately governed Admin execution flag and current approvals still apply.

Exit codes: `0` for disabled, successful check, or orderly shutdown; `2` for
invalid input/secret configuration; `1` for unavailable authority. Operator
output contains generic statuses without private paths or provider locators.

Normal jobs advance the independently protected journal head. A restart requires
an independent pin renewal and exact owner release for that head. An active pin,
verification key, secret, checkpoint mount or owner-release change stops new
attempts. SIGINT/SIGTERM allows the current bounded attempt to finish and starts
no further work. A failed attempt retains its durable owner/journal retry state.

A container can be built with `SERVICE_COMMAND=media-bound-photo-erasure` and
`--target runtime`. Privacy operator targets run as UID/GID `65532:65532`, without
service bootstrap or an HTTP listener. Provision mount ownership accordingly;
keep the checkpoint mount read-only and the journal writable. Container build
support does not certify live AWS role/retention configuration.
