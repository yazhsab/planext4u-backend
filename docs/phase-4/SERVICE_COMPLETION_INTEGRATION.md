# Service completion evidence and provider rejection

Updated: 2026-11-03. Source integration; external provider/device acceptance is
separate.

Service providers upload completion photographs with purpose
`SERVICE_COMPLETION`, JPEG or PNG, at most 10 MiB, with the booking UUID as
`resource_id`. The existing private processor must attest this purpose before
the asset becomes READY. Photographs remain confidential and cannot resolve
through public presentation APIs.

The durable booking completion command checks the authenticated actor is the
booking's actual provider and consults the media authority using that provider,
tenant, country, purpose and booking UUID. Pending, rejected, differently owned,
wrong-purpose or differently bound photographs cannot complete the service.
Missing media authority returns a retryable dependency error. A successfully
submitted photograph moves the booking to customer confirmation, not final
completion. The customer still owns confirmation and dispute decisions.

Apply media migration 5 before this runtime. The media processor bridge must
support `SERVICE_COMPLETION`. Configure the transaction runtime's existing media
reference validator on `booking.PostgresService` as well as the other domains.

New start codes use cryptographic randomness. Provider mutation responses and
their replays do not contain customer start codes. New PostgreSQL command replay
payloads omit them, while the existing encrypted booking column supports customer
retrieval. Service-start command fingerprints use a keyed HMAC rather than a
plain digest of a six-digit code. Booking migration 4 removes historical plaintext
start codes from replay payloads; rollback never reconstructs those secrets.

Before upgrading an environment that has accepted appointments using the older
deterministic issuance algorithm, allow those codes to expire or reconcile those
appointments through an approved cutover process. This migration does not invent
new appointment state or silently regenerate a customer's existing code.

Provider declines require a reason and first persist `DECLINE_REQUESTED` before
contacting money authorities. The pending booking cannot be accepted or started.
An automatic recovery worker resumes that decision after dependency failure or
process restart. They delegate wallet reversal and refund
intent to the authoritative wallet/payment runtimes. Automatic decline uses
`RequestRefundOnce`, so a transport timeout cannot cause another external refund
POST on retry. An existing matching unresolved refund intent can release a
declined booking while preserving its actual financial status; DECLINED never
means that a refund is settled. Signed payment outcomes remain authoritative.
Declined booking reads refresh their payment projection from that authority.

If a dependency fails before a durable refund intent exists, the booking stays
decline-requested until recovery succeeds. The provider decision immediately
releases appointment capacity even while finance remains unresolved. Wire
`RecoverProviderDeclines` into the transaction recovery loop. No live
bank/payment calls or production migrations are part of repository tests.

Verification covers fake-only unit tests and isolated PostgreSQL booking/media
suites: evidence authority absence and rejection, exact canonical resource scope,
processor readiness, public-URL denial, OTP response/replay redaction, keyed
fingerprints, duplicate-safe wallet compensation and provider decline replay.
