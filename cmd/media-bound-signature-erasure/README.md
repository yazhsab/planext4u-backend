# Bound delivery signature erasure worker

Build with `go build ./cmd/media-bound-signature-erasure`. The command
supports `check` and `run` and starts disabled. Set
`MEDIA_BOUND_SIGNATURE_ERASURE_ENABLED=true` only for an independently
provisioned and released scope.

Use the `MEDIA_BOUND_SIGNATURE_ERASURE_` prefix for these settings.

| Suffix | Value |
| --- | --- |
| `PIN_FILE` | Private independent current Media16 restore pin |
| `JOURNAL_DIR` | Absolute private journal directory |
| `CHECKPOINT_DIR` | Absolute private checkpoint store, mounted read-only to the worker |
| `JOURNAL_KEY_FILE` | Private 32-byte raw journal key |
| `CHECKPOINT_PUBLIC_KEY_FILE` | Private 32-byte raw Ed25519 verification key |
| `CHECKPOINT_REQUEST_KEY_FILE` | Private separate 32-byte raw authority request key |
| `CHECKPOINT_SOCKET` | Absolute path of the authority's `0600` or `0660` Unix socket |
| `DATABASE_LOGIN_ROLE` | The separate restricted PostgreSQL login |
| `DATABASE_URL_FILE` | Private PostgreSQL URL file for that exact login and database |
| `AWS_PARTITION`, `AWS_ACCOUNT_ID`, `AWS_REGION`, `BUCKET` | Exact dedicated S3 namespace from the restore pin |
| `UPLOAD_ROLE_ARN`, `WORKER_ROLE_ARN` | Separate IAM roles from the scoped namespace policy |
| `BARRIER_SEAL_FILE` | Private separate 32–64-byte raw barrier seal |
| `DRAIN_SECONDS` | Required integer, 1–86,400, matching the verified upload drain |
| `INTERVAL_SECONDS` | Optional integer, 1–300, default 5 |
| `MAX_FILES` | Optional positive journal scan limit, defaulting to the package maximum |

Keep the independent pin and credential files outside the journal and
checkpoint roots. The roots use mode `0700`. Mount regular credential files
with mode `0400` or `0600`. Keep the checkpoint signing key and store write
access with the checkpoint authority. Use a restricted database login with
`NOINHERIT` and one non-inheriting membership allowing `SET ROLE` to
`planext4u_media_bound_erasure_runtime`. That group remains `NOLOGIN`.
The worker validates both PostgreSQL identities and requires the exact scoped
routines. It rejects ordinary Media membership, table access, and broader
callable Media privileges.

`check` verifies the exact protected signed checkpoint, complete journal,
namespace fingerprint, credential and socket configuration, and the released
Media16 incident using the dedicated role. `run` performs those same gates
before initializing AWS. It assumes the dedicated worker IAM role using the
existing namespace and provider preflight. The checkpoint client verifies
signed protection acknowledgements during jobs. The command reports only
generic status.

Startup requires the external pin to match the independently protected
latest head exactly. An ordinary job can advance that head while the worker
runs. Restart then requires deliberate pin renewal and exact owner release
for the new checkpoint. The running process stops before its next attempt
if the independent incident pin or its exact owner release changes.
SIGINT and SIGTERM allow the current bounded attempt to finish and then
stop the worker.
