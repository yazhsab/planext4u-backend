# Governed automatic Q-commerce dispatch

New warehouse/micro-hub orders enqueue an `ordering.qcommerce_ready_dispatches`
intent in the actual READY transaction. A retryable worker derives pickup,
delivery, dedicated rider audience and inventory custody from the purchased
route and current authoritative source adapters. It never invents an earning
rate or an administrator MFA session.

Before Q-commerce quotes are enabled, install an independently approved
`SET_QCOMMERCE_DISPATCH_POLICY` for the exact tenant/country/currency, an AES-256
keyring, the runtime bridge and a configured customer notification channel.
There is no enabled default tariff. Gross earning is approved base plus the
rounded-up per-kilometre amount; a result above the approved maximum fails
instead of silently capping. The exact policy version and source proof are
frozen before task creation. Later policy changes do not reprice that task.

`Available` checks configured runtime dependencies and calls channel readiness
when supported. The production HTTP client requires an actual configured PUSH
provider and both published version-1 templates in the exact tenant/country:

* `qcommerce-rider-offer`, variables: `facility_label`
* `qcommerce-customer-code-ready`, variables: `order_id`

Publish an `en` template for each; a device locale without a translation uses
that explicit fallback. Migration does not publish templates or enable any
policy. Provider availability here means configured transport, not a promise
that a device accepted a notification. Normal notification consent,
transactional preferences and participant lifecycle checks remain effective.

Delivery codes are cryptographically random six-digit values. AEAD ciphertext
and a separate domain-derived HMAC verification digest bind tenant, country,
task, customer and revision. The ordinary task OTP column also stores the
keyed digest for governed tasks; a database reader cannot enumerate the small
code space from an unkeyed hash. Keep all still-needed old keys during rotation
(at most eight keys). The runtime must retain its key file across restarts.

Only the authenticated customer's own no-store endpoints expose plaintext:

* `GET /v1/orders/{order_id}/delivery-codes`
* `POST /v1/orders/{order_id}/delivery-codes/{task_id}/reissue`, with expected
  revision and a stable idempotency key

Notifications contain only a code-ready deep link. No plaintext code is put
in push, inbox delivery data, immutable source authority or task seed JSON.
Five wrong guesses lock the current revision; failed guesses commit separately
so a rejected POD transaction cannot reset the counter. Customer reissue and
delivery serialize on task/OTP records, invalidate the previous value and
preserve replay receipts. Waiting unassigned tasks rotate expired codes before
offering them, without changing purchased earning terms.

`fulfillment.settlement_task_origins` contains only tasks with a successfully
created governed source/OTP authorization. Operator-seeded legacy tasks do not
become verified payable labor by having an arbitrary earning number. Current
customer refunds do not erase the immutable source of labor already delivered;
the separate settlement authority validates the actual delivered rider terms.

Validation uses disposable, owned PostgreSQL databases with real restricted
ordering/fulfillment/admin/notification roles:

* `QCOMMERCE_AUTOMATION_DATABASE_TEST_URL` —
  `TestPostgresQcommerceAutomationRequiresGovernedTariffAndSecureCustomerCode`
* `QCOMMERCE_NOTIFICATION_DATABASE_TEST_URL` —
  `TestPostgresQcommerceNotificationTransportReadinessPrivacyReplayAndLifecycle`

The delivery fixture uses a scoped synthetic media authority at the POD
boundary and synthetic push transport. These tests do not claim a live media
upload, live FCM delivery or an external bank/provider payout.
