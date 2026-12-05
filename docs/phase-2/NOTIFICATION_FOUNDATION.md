# Notification foundation

`BE-P2-009` establishes a provider-neutral notification core for email, push, WhatsApp and in-app delivery.

## Guarantees

- Security messages cannot be disabled. Transactional messages honor an explicit opt-out; marketing messages require both current consent and an enabled channel preference.
- A queue command uses a tenant-scoped idempotency key. The delivery row and `planext4u.notification.delivery.requested.v1` outbox event are inserted through one repository transaction boundary.
- Only immutable, published template versions are accepted. Publishing validates locale, channel, declared variables, unresolved placeholders, body limits and email-header line breaks. Missing locales fall back to the published English version.
- Recipient addresses and device tokens are represented by opaque contact references. They are absent from outbox events and synthetic fixtures.
- Provider adapters classify failures as retryable or permanent. Retryable failures return the delivery to `QUEUED` so the messaging foundation can apply its bounded retry/DLQ policy; permanent failures are consumed as `FAILED`.
- Provider receipts are tenant-scoped and idempotent. Delivered, failed and suppressed states are terminal.

## Production adapters

The `Repository.Queue` implementation must use a single database transaction for the delivery and outbox insert. Provider webhook handlers must verify the provider signature before calling `RecordReceipt`. Provider credentials belong in the deployment secret store and must never be included in commands, events, logs or database rows.

## Evidence

`BE-NOTIFY-001` covers consent and preference suppression, essential security delivery, locale fallback, strict template rendering, command idempotency, transactional outbox data, retryable and permanent provider degradation, optimistic preference updates, immutable publishing and duplicate receipt handling.

## Verified order email and dispatch recovery

Identity migration 26 makes the current Firebase UID available through a
scoped notification-only function. The recipient mailbox is resolved at send time. The email adapter asks Firebase for the
current verified mailbox and checks contactability and channel preferences
again before dispatch. Email confirmation is queued once for an India order
even when push delivery is temporarily unavailable.

Notification migration 8 adds an exact worker claim token and a durable
email dispatch marker. A worker can recover an expired claim that never
reached dispatch. If the worker disappears after the marker, the delivery
is recorded as `FAILED` with `PROVIDER_RESULT_UNKNOWN` for investigation.
That outcome has no automatic resend. A definite provider rate-limit
rejection can still retry after backoff with the same delivery ID. Older
in-flight emails and emails already requeued by the unfenced lease recovery
are treated as ambiguous at upgrade.

Stop older Notification workers before applying Identity 26 and
Notification 8, then start the matching Notification build. The new binary
checks the queue schema at start and readiness. When email is configured,
it also checks the verified-recipient function at start and readiness.
Complete or investigate active marked email claims before downgrade.
A signed provider receipt is required for independent proof of mailbox
delivery.

Run `make test-notification-integration` for PostgreSQL queue, contactability,
verified email dispatch and Q-commerce notification checks. The runner
creates and removes disposable databases. The verified-email integration
uses an isolated Firebase lookup and provider transport, and covers delayed
recovery, lost acknowledgment, exact idempotency, and recipient revocation.

## Signed Resend delivery receipts

Notification migration 9 stores a randomly generated dispatch reference in
the same database write as the email dispatch checkpoint. The sender passes
the opaque reference as a Resend tag. The signed webhook can recover a lost
send acknowledgment using that exact reference and the expected sender.
Resend message IDs are bound to one delivery. Pre-upgrade sends without a
reference require provider-side investigation.

Set `RESEND_WEBHOOK_SECRET_FILE` on Notification to the absolute path of a
private `whsec_` signing secret. The callback can run while the sender is
paused. Add the exact route
`/v1/provider/notification-receipts/resend` to Gateway `UPSTREAM_ROUTES`
using the Notification origin. Add the same route with `["POST"]` to
`ANONYMOUS_ROUTES`. This permits Resend's signed POST without an app session.
The callback is unavailable without the signing secret.

Resend signs the original request body and the Svix ID and timestamp.
The receiver validates the signature and a five-minute attempt window.
The event ID deduplicates exact replays. Verified delivery and failure
events advance the matching order email. Delays and transient bounces
remain eligible for a later provider outcome. A conflicting terminal
event is retained for review while the established outcome is preserved.
No recipient addresses, subjects, message bodies or raw webhook payloads
are stored by the receipt handler. A delivered event confirms acceptance
by the recipient's mail server.

Use `make test-notification-integration` to exercise the callback with
simulated Resend signatures and PostgreSQL. Use a dedicated provider webhook
for each environment. Configure it for the sent, delivered, delivery delayed,
bounced, complained, failed, and suppressed events. Downgrade is guarded
when dispatch references or receipts exist.

[Resend signature guidance](https://resend.com/docs/webhooks/verify-webhooks-requests)
· [Resend event reference](https://resend.com/docs/webhooks/event-types)
· [Svix signature protocol](https://www.svix.com/guides/receiving/receive-webhooks-with-go/)

## Admin order email review

Notification migration 10 provides the review projections. Under **Email delivery**,
an operator with Communications read and support access can filter by current
status or look up an exact order or delivery ID. The page shows provider
acceptance, confirmed delivery, suppression and uncertain outcomes. Opening a
delivery shows the typed signed receipt history and any conflicting evidence.

Both reads are scoped to the current India tenant. They hold the configured
Communications policy locks through the read and page by stable delivery or
receipt references. The Admin runtime can execute two bounded PostgreSQL
projections. The projections expose neither recipient information nor sender
hashes, dispatch tags, rendered message content or arbitrary provider errors.
A provider message ID is shown only for a correlated Resend dispatch.

Run `make test-notification-integration` for the scoped read and the sender and
receipt checks. Run `npm run verify` from `admin-web` for the Admin workspace.
[PostgreSQL function privilege guidance](https://www.postgresql.org/docs/17/sql-createfunction.html#SQL-CREATEFUNCTION-SECURITY)

## Approved order confirmation templates

Admin migration 16 and Notification migration 11 add tenant-scoped publication
for the English India order confirmation. Open **Email templates** to prepare
a subject and plain-text message. Include `{{order_id}}` in either field and
check the sample preview before submitting. The requester and approver both
need Communications Publish and fresh MFA. The second administrator reviews
the exact draft in **Operations**. A new publication requires a fresh review
if the active version changed after submission.

An approval publishes an immutable version. The page shows the active version
and its history. To restore earlier wording, use the earlier version as a draft
and submit it for independent approval. A new order uses the latest approved
version. The configured `ORDER_NOTIFICATION_TEMPLATE_VERSION` applies until
the first Admin publication. Queued emails keep the rendered content and
version recorded when they were created. Replaying the same order returns the
existing delivery.

Stop Admin and Notification before applying Admin 16 followed by Notification
11. Restart both with the matching build. Downgrade in reverse order when
the publication ledger is empty. The Notification downgrade refuses to
remove approved history. Validate the owner boundary, retry behavior and
queue versioning with `make test-notification-integration`. Template publication
and sender activation use independent controls.

## Current marketing consent

Marketing delivery uses the same Identity consent history as the app's
account controls. A delivery requires an explicit grant for the version of
the optional Marketing policy published for its tenant and country. A newer
withdrawal takes precedence, including a withdrawal recorded under a different
policy version. A missing, malformed or ambiguous published policy suppresses
the message. The channel preference must also be enabled.

Configuration migration 36 and Identity migration 27 add narrow readers for
the active policy and latest consent. Notification reads a Boolean decision
and keeps current recipient authority through queueing and dispatch. The
worker rechecks marketing channel preference after Firebase credentials and
the current device token are resolved. Source outages keep deliveries in the
retry queue. Older rows in `notification.consents` remain available to the
existing account export path as historical data.

Apply Configuration 36 before Identity 27 while Notification is stopped.
The matching Notification build checks both readers through the current
recipient authority at startup. For rollback, stop Notification and reverse
the migration order before restoring the earlier build. Run
`make test-notification-integration` for the published policy, consent history,
withdrawal and provider transport checks.

## Segmented push broadcasts

Under **Broadcasts** in the India Admin workspace, choose a computed audience,
enter plain-text push copy and add the approval reason. Sending can begin
after approval or at the selected India time. A second administrator reviews
the exact copy, schedule, rule revision and membership generation in
**Operations**. Both administrators need current Communications Publish and
fresh MFA. Refresh the audience and submit again if it changed before approval.

Approval records the existing audience membership and enabled device snapshot.
Later membership and device additions apply to later broadcasts. Each queued
device delivery uses a stable key so a worker can resume after a crash or lost
queue response. Dispatch checks account eligibility, the current published
marketing consent and the current channel preference. The device must still
belong to the original scope. The dispatch window ends a day after the due time.

A cancellation requires independent approval. It stops work that has yet to
enter provider dispatch. The history shows pending, stopped, suppressed, failed,
unknown and provider-accepted counts. An unknown provider outcome is recorded
for investigation and stays out of automatic retries. A confirmed rate-limit
or authentication rejection can retry within the dispatch window.

Apply Configuration 37, Admin 17 and Notification 12 in that order with Admin
and Notification stopped. Restart with the matching build. In an environment
with qualified Firebase credentials and recipient authority, set
`SEGMENTED_PUSH_ENABLED=true` on Notification to run the worker. The default
keeps broadcast deliveries on hold. A local approval can be rehearsed with
disposable data while providers are off. The migration downgrade refuses to
drop an existing broadcast ledger.

`make test-notification-integration` covers the Admin API, scoped audience
snapshot, consent, cancellation, scheduling, device unregister, queue recovery
and simulated Firebase acceptance and ambiguity.
