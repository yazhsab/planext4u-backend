# Downloadable account data

This module creates a portable ZIP for the signed-in account's selected country
and shared account records. It supplements the existing identity-only
`GET /v1/me/data-export`; that endpoint keeps its original response contract.
Implementation and focused validation do not, by themselves, activate this
feature or certify a production release. The current accepted laptop checkpoint
is recorded separately in `PRD_OPERATIONAL_AUTHORITY.md`.

## Ownership and coverage

The registry contains 120 explicit datasets across identity, transaction,
catalog, administration, media, notifications and support. Transaction owns the
order, food, booking, payment, wallet, vendor, rider, settlement, social, emergency
and local-vertical projections used by its process. Each reader uses its existing
domain runtime role. A new identity function returns only whether the exact
tenant/country/account/session is currently eligible; it grants no cross-domain
table access or business permission.

Each source verifies the normal signed user JWT and checks that current-session
predicate before and after its read-only query. Disabled accounts, revoked or
expired sessions and effective deletion requests fail closed. Ownership of
retained records is independent of the account's current operational role.
Ordinary business routes retain their existing role checks. The existing token
protocol still requires at least one original token role; this module does not
introduce role-empty token issuance or refresh.

Mobile adds an account-only privacy entry for retained, unsupported app-role
metadata backed by an existing nonguest credential. This does not guarantee
mobile recovery after all current database roles are removed: ordinary business
authentication and its credential-clearing behavior remain unchanged. The API's
retained-owner access and this narrower mobile fallback are separate guarantees.

Fields are allowlisted in `internal/accountexportsources/registry.go`. The ZIP's
manifest includes each dataset's field definitions and exclusions. Credentials,
provider destination tokens, OTP/proof material, internal recovery commands,
private cursors, raw provider payloads and other people's private contact fields
are excluded. Domain-owned decryption occurs inside the owning service. Media is
represented by metadata and opaque references; media bytes and signed access
URLs are excluded. Social and delivery-chat exports include authored content;
support and emergency threads remain scoped to the owner's ticket or request.

Profile, roles, consent, deletion and security history, notification preferences
and marketing consent are tenant/account-global. Other datasets are scoped to
the selected country and account. The manifest identifies each dataset's scope.

## Consistency and limits

An export is **not an atomic cross-service snapshot**. Creation time fixes the
job's membership cutoff where a dataset has a creation timestamp. Mutable current
state, such as carts and preferences, is explicitly marked
`current-retained-state`. Existing rows can change between source reads. Original
completed pages remain immutable across retries; a lost acknowledgement does not
refetch and replace that page. Each page records its observation time privately;
the public manifest reports the job cutoff and consistency model.

The archive contains `manifest.json` and `data/<dataset>.jsonl`. It includes field
definitions, dataset membership/scope, record counts and data checksums. It never
contains the encrypted coordinator's request/next cursors or delegated bearer.
Every required dataset must complete before the job becomes `READY`.

Technical bounds are 100 records and 1 MiB per source page, 4,096 pages, 512 MiB
of private uncompressed page envelopes, 128 datasets, and 32 MiB for the complete
compressed ZIP. Exceeding a bound fails the job; no truncated or partial archive
is offered. These bounds are unrelated to legal retention of source records.

## Client contract and recovery

| Request | Behavior |
| --- | --- |
| `POST /v1/me/data-export-jobs` | Body `{"purpose":"ACCOUNT_DATA_EXPORT"}` and a stable `Idempotency-Key`; returns `202` and the owned job. |
| `GET /v1/me/data-export-jobs` | Bounded owned history with an opaque cursor. |
| `GET /v1/me/data-export-jobs/{job_id}` | Owned progress, expiry, safe error code and permitted next actions. |
| `POST /v1/me/data-export-jobs/{job_id}/resume` | Same explicit purpose and a new stable command key; supplies current sign-in authority to an `AUTH_REQUIRED` job before its original expiry. If the state changed meanwhile, `202` acknowledges a durable no-op receipt with the actual current state. |
| `GET /v1/me/data-export-jobs/{job_id}/download` | Authenticated `200 application/zip` attachment with exact byte length and SHA-256. No bearer download URL. |

The states are `QUEUED`, `RUNNING`, `RETRY_WAIT`, `AUTH_REQUIRED`, `READY`,
`EXPIRED` and `FAILED`. Source or key outages retain the original job and its
completed pages. A fresh sign-in can resume an authorization interruption with
the same owner, cutoff, expiry and cursors. A changed idempotent command cannot
replace the original receipt. The owner admission limit applies after receipt
lookup, so retrying an uncertain accepted command does not consume another slot.
An acknowledged resume does not imply that an expired, failed or already-ready
job restarted; its returned state and `can_resume` flag remain authoritative.

The backend commits progress only while its lease, credential revision, current
session and database-clock expiry remain valid. The download verifies stored
ciphertext and whole-archive integrity before headers, then checks current
session and database expiry before each bounded output chunk. An interrupted
download must be discarded; a client accepts only the complete expected ZIP.

All three mobile apps use their existing authenticated/refresh transport and
scoped encrypted cache. Download is an explicit action; save is a separate
explicit action through the system file picker. Logout or account disposal
purges app-managed archive data and prevents late responses from writing into a
new account. An uncertain create/resume receipt journal remains scoped to its
original owner for recovery.

A completed user-saved ZIP is a readable personal-data file at the user's chosen
location. The app does not automatically open, share, upload or delete it. Server
expiry and logout do not revoke or erase that completed external file.

## Configuration and activation

Both capability flags default to false. Disabled services start without the new
schema or keys; the new export endpoints return an unavailable response. Enabled
services fail readiness if required source schema, grants, keys or decryption
hooks are unavailable. Apply the forward-only identity 17 migration as part of
the validated migration cohort; never rewrite an already applied migration.

Gateway deployments can opt in to `ACCOUNT_EXPORT_ROUTES_REQUIRED=true`. This
startup guard requires each exact owner prefix in `UPSTREAM_ROUTES`:
`/v1/export-sources/identity`, `/v1/export-sources/transaction`,
`/v1/export-sources/catalog`, `/v1/export-sources/media`,
`/v1/export-sources/notification`, `/v1/export-sources/support` and
`/v1/export-sources/administration`.
A general `/v1/export-sources` route, a leaf route, a trailing slash or the
fallback upstream does not satisfy the guard. The guard defaults off for
existing configurations and does not activate source services. Existing
service-origin validation remains in force; the guard does not replace endpoint
health checks or prove that a configured origin serves the intended owner.

Each of the seven source processes requires:

| Variable | Required value |
| --- | --- |
| `ACCOUNT_EXPORT_SOURCES_ENABLED` | `true` to activate its explicit owner source routes. |
| `ACCOUNT_EXPORT_SOURCE_CURSOR_KEY_FILE` | Protected file containing exactly 32 random bytes, or their base64 encoding; keep stable while jobs using its cursors can resume. |
| `ACCOUNT_EXPORT_SOURCE_JWT_PUBLIC_KEY_FILE` | Normal user JWT RSA public key, regular file with no group/world write permission. |
| `ACCOUNT_EXPORT_SOURCE_JWT_ISSUER` | Exact normal user issuer. |
| `ACCOUNT_EXPORT_SOURCE_JWT_AUDIENCE` | Exact normal user audience. |
| `ACCOUNT_EXPORT_SOURCE_JWT_KEY_ID` | Exact normal user key identifier. |

Identity additionally requires:

| Variable | Required value |
| --- | --- |
| `ACCOUNT_EXPORT_ENABLED` | `true`; paired identity source capability must also be enabled. |
| `ACCOUNT_EXPORT_TTL` | Explicit technical artifact lifetime between one minute and 30 days. No legal-retention default is inferred. |
| `ACCOUNT_EXPORT_MAX_ACTIVE_JOBS` | Explicit per-owner admission bound between 1 and 5. |
| `ACCOUNT_EXPORT_ARTIFACT_DIRECTORY` | Absolute, dedicated private `0700` filesystem directory with sufficient bounded capacity. |
| `ACCOUNT_EXPORT_KEYRING_FILE` | Absolute private regular file with the dedicated versioned AES-256 key ring below. |
| `ACCOUNT_EXPORT_CURSOR_KEY_FILE` | Absolute private file containing 32 random bytes or their base64 encoding for owned job-history cursors. |
| `ACCOUNT_EXPORT_GATEWAY_ORIGIN` | Exact configured gateway origin, HTTPS outside development. Development HTTP is restricted to localhost or a loopback IP. No credentials, query or path. |

Key-ring shape, with values supplied through protected configuration rather than
committed source:

```json
{"current_version":1,"keys":[{"version":1,"key_base64":"<32 random bytes as base64>"}]}
```

Retain prior artifact-key versions until the jobs they protect are expired and
cleaned. Missing retained keys cause retry/unavailable behavior rather than
claiming that data is absent. Source cursor keys are separate from the versioned
artifact ring and must remain stable until affected jobs drain or expire.
Domain encryption keys remain in their existing owning process.

Activate paired source processes and gateway routing before accepting new jobs.
The gateway forwards a verified original bearer only on exact export routes;
ordinary request headers cannot substitute an account or delegated credential.
Redirects are refused. The dedicated identity coordinator pool holds no database
connection during source HTTP or filesystem work. Download uses a bounded
60-second transport/server timeout. Ordinary gateway request timeouts remain
unchanged. Enabling export jobs raises the identity server's write timeout to
60 seconds for its listener; that listener remains behind the gateway's
per-route timeout.

## Storage, cleanup and acceptance

Generated pages, delegated credentials and archive parts are encrypted with
purpose-, key-version-, owner- and job-bound AES-GCM. Credentials additionally
bind their exact session and revision. There is no plaintext temporary ZIP on
the server. Files are private and published atomically without overwriting an
earlier accepted page. Storage is rooted with `os.Root`, never a user path.

Database time controls expiry. Cleanup clears delegated credentials and writes a
durable opaque per-job tombstone before deleting generated encrypted files.
Acknowledged cleanup prevents late writers from recreating that job, including
another store instance. Retired decryption keys are not needed for cleanup.
This worker does not erase source records or set financial/legal retention.

Release acceptance must bind one immutable combined backend source and API
contract to actual PostgreSQL/race gates, source privacy/ownership tests,
artifact corruption/restart/cleanup tests, all three mobile suites and all six
native development builds. Local installation and emulator checks follow that
acceptance, with protected backup/rollback evidence before migration or runtime
changes. Production provider, signed distribution, physical-device and
operational acceptance remain separate requirements.
