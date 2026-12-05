# Notification contactability

This is a prospective notification admission check. It does not erase an account
or change historical payment, refund, wallet, supplier, franchise or participant
operational authority.

NOTIFICATION_CONTACTABILITY_ENABLED=true requires identity migration 18 and
actual EXECUTE permission on the new narrowly scoped Boolean. Startup and
readiness fail closed when that authority is missing. An absent flag or false
keeps the 215 behavior only while the new function is absent. Once identity 18 is\ninstalled, OFF is refused at startup/readiness; other values are rejected.
The existing 215 migration files remain unchanged.

The current tenant/identity must exist and be enabled. A COMPLETED deletion or
SCHEDULED deletion whose original effective deadline has passed, measured by the
database clock, denies admission. Future and cancelled requests remain allowed.
The selected country must be supported (IN or NG); account deletion is global
to the identity. No session, current application role or operational ONLINE
status is required by this Boolean. SECURITY retains its preference and
operational-status exemptions, but has no exemption from contactability.

Production callers always supply a subject: order updates name the original
customer, and Q-commerce updates name the customer or rider. Login OTPs use the
identity provider bridge. There is no subjectless or pre-account bypass.

The notification-owned composite guard uses a separate purpose-restricted pool.
It holds one READ COMMITTED read-only transaction and the existing tenant shared
lock for both contactability and, for non-security messages, the unchanged
participant operational predicate. This avoids nesting the same locks through
different pooled transactions. Repository and authority pools can each have one
connection.

Admission is checked at enqueue, again inside the queue transaction after
insertion/outbox lock waits, before the service invokes a provider, and in FCM
after device resolution/OAuth token acquisition immediately before HTTP dispatch.
The actual endpoint must match the admitted subject, tenant and country. No
client header or payload can supply the internal admission context.

A definite denial is durably SUPPRESSED with RECIPIENT_NOT_CONTACTABLE (or the
existing participant reason); a mismatched endpoint uses RECIPIENT_SCOPE_MISMATCH.
An authority outage rolls back a new queue insert or returns an already-claimed
delivery to its durable retryable queue with an authority-unavailable error.
Existing idempotent and terminal provider receipts remain truthful.

A provider request that has already started cannot be recalled by a local
suppression record. A send admitted before a future deletion deadline can finish
after that deadline, retaining the real acknowledgement. Subsequent dispatches
are denied. The bounded existing provider context remains in force. This module
does not claim provider cancellation, physical erasure or a legal retention
period.

Focused acceptance is
TestPostgresNotificationContactabilityDeniesEffectiveDeletionWithoutChangingMoneyAuthority
with NOTIFICATION_CONTACTABILITY_DATABASE_TEST_URL against a new disposable
cohort 216 database. It uses actual notification_runtime grants, separate
MaxConns=1 pools, database-clock wait crossings, SECURITY/rejected/preference
exceptions, cancelled/future/completed deletion, scope and grant/schema outages,
FCM token-wait denial, durable recovery and truthful in-flight acknowledgements.
All provider implementations in the fixture are controlled local fakes; no live
identity, notification or financial provider is contacted.

Rollback limits: this is a forward-code startup/readiness safeguard. A legacy
215 binary does not know the new contactability authority. Rolling that binary
back is incident recovery with a privacy risk, not a schema-enforced guarantee
that old code cannot send. Local216 activation must explicitly set the flag true.
Readiness does not recall or cancel already-started provider work.
