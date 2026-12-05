# Service destination handoff

Updated: 2026-11-04.

New service bookings require `address_id` in the create command. The server
resolves an active saved commerce address owned by the authenticated
tenant/country/customer. It requires a real street address and checks that its
postal code matches both the held appointment location and the offering's service
zones. These checks run before wallet redemption or payment creation.

Booking migration 5 preserves the hold's postal code and stores a nullable
`service_address` snapshot on the booking. New snapshots include the saved
address ID/revision, label, street lines, locality, postal code, country and any
paired validated coordinates. They contain no phone number or customer identity
ID. Saved-address edits or deletion do not change a booking's destination.
Resolution uses the booking creation transaction's serializable snapshot; the
booking runtime receives only read permission on the commerce address table
through commerce-owned migration 6.

Customers select a complete matching saved address before booking and see the
booked destination on the detail screen. The mobile create command uses a stable
key for the held appointment, including when a response is lost. An ambiguous
response asks the customer to retry/check their bookings without claiming that a
payment could not have happened.

Providers receive the exact destination after acceptance and during travel,
arrival, start verification, work, evidence submission and pending customer
confirmation. Requested, declined, cancelled, completed and other terminal
projections omit it. Provider mutation replays recheck the current lifecycle, so
an old accepted response cannot disclose the destination after cancellation or
completion. The canonical vendor queue uses the same visibility rule.

Historical bookings and holds receive no invented destination. Existing
bookings with a null destination cannot begin travel or start service; they need
support resolution. The vendor queue suppresses their active fulfillment
actions. Existing pre-migration holds expire and must be recreated before a new
booking can bind a destination. There is no public address-repair endpoint in
this change.

Unit/race and isolated PostgreSQL checks cover foreign/inactive addresses,
hold-postal mismatch, financial-effect ordering, immutable snapshots,
pre-acceptance redaction and terminal mutation-replay redaction. Mobile tests
cover saved-address selection, missing/incomplete addresses, actual address ID
submission, stable retries and the narrow text-scaled booking layout.
