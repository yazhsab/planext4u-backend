# Customer-owned recovery discovery

`GET /v1/payments/recovery` accepts only `limit` (1–50, default20) and an opaque
`cursor`. Trusted gateway customer role and tenant/country/subject headers define
scope; no body, legacy payment ID, contact, provider ID, offset or client-supplied
scope is accepted. The existing fresh gateway identity/session decision remains
required. The payment reader uses exact scoped owner columns, without raw
identity grants or a provider request.

The response is never cached. Each item contains only `payment_id`, `status`, and
`created_at`; it excludes order references, handoffs/redirects, provider IDs,
contacts, amount, credentials, and command keys. All nonterminal payments and
unknown initialization/refund operations remain discoverable regardless of age. Their recovery status is `INITIALIZING` or `REFUNDING`, overriding an old
terminal row hint. Unknown operation/state maps to `UNKNOWN`. Signature-invalid
and refund-failed remain unresolved at any age; a bad signature is not proof that
no bank capture occurred. A terminal detail GET never clears this unresolved
membership; only a fresh complete discovery can release its previous flag.
Final statuses are discoverable for seven days since their last update, matching
the legacy local cache lifetime. This is only a recovery-discovery filter. It
neither deletes historical records nor changes financial retention policy.

The page includes `as_of`, `terminal_since`, and optional `next_cursor`.
Pagination uses immutable createdAt/ID ordering with an initial upper time bound.
Cursors expire after15minutes, encrypt the position, and authenticate the exact
actor, tenant, country, and recovery purpose. Updates are current per page; this
is not a durable database snapshot. A cursor remains valid after restart with the
same dedicated key. Rotation invalidates old cursors and callers restart from
the first page. Source failure returns retryable503, never an empty ownership
proof; incomplete pagination cannot establish absence.

Runtime enables this optional capability with
`PAYMENT_RECOVERY_CURSOR_KEY_FILE`: exactly32 raw bytes in a protected regular
file (0400/0600; no symlink). Whitespace is significant. There is no generated,
provider-derived, or process-local fallback. A missing setting returns503 for
this endpoint and preserves existing payment flows/readiness. Invalid configured
key material fails startup. Once configured, readiness checks actual SELECT
access to the exact original source fields.

Discovery performs bounded read-only transactions, one connection, a3-second
operation deadline and2.5-second statement deadline. The existing scoped unique
index supports the first implementation; a dedicated ordering index can be
added later alongside the separately owned financial migration cohort if actual
volume requires it. No applied migration is rewritten.

A mobile upgrade may compare an unscoped local legacy ID only with exact IDs
returned by successful own-scoped pages. Persist the matching ID in the durable
encrypted scoped store before conditionally clearing that same legacy value.
Unknown ownership, an outage, an expired cursor, or no completed pagination must
leave quarantined legacy data untouched. This API does not itself adopt a local
record, retry a provider operation, charge, refund, or prove capture/fulfillment.

Gate: `CUSTOMER_PAYMENT_RECOVERY_DATABASE_TEST_URL`,
`TestPostgresCustomerPaymentRecoveryDiscoveryIsReadOnlyScopedOpaqueAndRestartStable`
in `internal/checkout`, using the accepted208 migration cohort and actual
`planext4u_payment_runtime` with MaxConns1.
