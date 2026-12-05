# Account export source readers

`Registry(group)` is the required field and exclusion manifest. Groups are
`identity`, `transaction`, `catalog`, `media`, `notification`, `support`, and
`administration`. Dataset IDs retain their group prefix. Sources expose only
`GET /v1/export-sources/{group}/{dataset}` with `job_id`, `cutoff_at`, `cursor`,
and `limit` (1–100). There is no owner, tenant, country, role or arbitrary query
parameter. Unknown datasets, unsupported records, unavailable grants/ciphers,
and oversized pages fail rather than completing with missing data.

The handler independently verifies the normal RS256 user bearer and ignores
caller scope headers and administrative cookies. The gateway preserves this
verified bearer only for its fixed export route allowlist. Each source opens a
READ COMMITTED, READ ONLY transaction, selects its existing purpose role, and
calls `identity.account_export_session_current` before and after the page read.
The Boolean serializes with identity mutations and checks the current session,
scope, disabled identity and effective deletion. Historical ownership does not
require the account to retain its original vendor or rider role.

Creation-cutoff datasets select retained rows whose original creation time is
at or before the job cutoff. Mutable values are observed on each page. Sources
without an immutable creation time are explicitly `current-retained-state`;
their `updated_at` is never substituted as a creation cutoff. The seven global
profile/consent/security/preference datasets are marked `tenant-account`; all
others are `tenant-country-account`. This is not a global database snapshot.
Current cart child rows use their parent ID and current line position; changes
to a cart during an export can therefore change its observed current contents.

Pagination encrypts and authenticates the owner, tenant, country, job, cutoff,
dataset and keyset position. It deliberately permits a new valid session of the
same owner to resume. Source cursor keys must remain available and unchanged
for the lifetime of active jobs. The coordinator rejects expired jobs; source cursors never grant independent
read authority. Every page is bounded to 100 records,
1 MiB, a five-second operation and a 3.5-second database statement timeout.
Records and nested original line data use explicit scalar projections; the
reader never exports `to_json(table.*)` or an entire purchased/private snapshot.

Classified contact and emergency location/message decryption run inside the
owning service using its existing cipher and the already-held source
transaction. Their readiness probes check actual read privileges. No source
read provisions profiles/accounts, creates bank sessions, performs financial
operations, issues media URLs, or calls external providers.

This export includes retained owner content and safe status/financial history.
It does not copy binary media, provider/bank/auth credentials, relay payloads,
counterparty private messages/contacts, private device linkage, or unstructured
operational proofs. The manifest names these exclusions. Authored DM and
delivery messages remain portable independently of current conversation state;
other-party DM/delivery message content is excluded. Request-owned support and
emergency threads retain their user-visible messages without staff identifiers.
Notification bodies are excluded
because they can retain one-time codes or links; template/status metadata is
included. Account deletion/retention enforcement remains a separate concern.

Runtime integration is additive and OFF by default. Enabling
`ACCOUNT_EXPORT_SOURCES_ENABLED=true` requires:

- `ACCOUNT_EXPORT_SOURCE_CURSOR_KEY_FILE`: protected regular file containing
  exactly 32 bytes, or standard base64 encoding of 32 bytes.
- `ACCOUNT_EXPORT_SOURCE_JWT_PUBLIC_KEY_FILE`, `ACCOUNT_EXPORT_SOURCE_JWT_KEY_ID`,
  `ACCOUNT_EXPORT_SOURCE_JWT_ISSUER`, `ACCOUNT_EXPORT_SOURCE_JWT_AUDIENCE`: the
  normal user JWT verifier, independent of administrator SSO.
- Identity migration 17 and every required owner source schema/grant/cipher.

Transaction uses existing source-owner roles. Administration uses the existing
admin purpose pool in its own normal-user JWT route, without granting those
tables to transaction. `Runtime.Wrap`, `Readiness` and `Route` preserve the old
application and readiness path when disabled. The coordinator must configure
all required source groups; a source failure must prevent a READY archive.

The focused real PostgreSQL gate is
`TestPostgresAccountExportSourcesAreOwnerScopedReadOnlyAndBounded`, controlled by
`ACCOUNT_EXPORT_SOURCES_DATABASE_TEST_URL` and
`P4U_MIGRATIONS_TEST_ROOT`. Run it only in a newly created disposable database.
