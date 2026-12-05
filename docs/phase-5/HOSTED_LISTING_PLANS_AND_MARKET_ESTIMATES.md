# Hosted listing plans and market estimates

Updated: 2026-11-04.

Paid plans use an authenticated provider-neutral hosted purchase bridge.
`MARKETPLACE_PLAN_PROVIDER_URL`, protected
`MARKETPLACE_PLAN_PROVIDER_TOKEN_FILE` and exact
`MARKETPLACE_PLAN_HOSTED_HOSTS` are configured together. The bridge is HTTPS
outside explicit loopback development, never follows redirects and only returns
allowlisted HTTPS checkout destinations.

The public customer starts a purchase at `POST /v1/marketplace/plan-sessions`
with `listing_kind,listing_id,plan` and a stable idempotency key. Current/status
and refresh routes resume a lost response or app restart. The backend verifies
canonical listing ownership, tenant, country, current publication and eligibility.
The client cannot supply an amount. Protected POST `/v1/listing-plan-sessions`
receives canonical scope and `client_reference`; GET `/{provider_session_id}`
returns matching scope/reference, provider ID, status, hosted-session expiry,
`price:{amount_minor,currency}`, immutable `catalog_version`, and optional
`continue_url,verified_until,payment_status`. Responses are strict, bounded JSON.
The bridge must resolve repeated starts idempotently by `client_reference`.

`VERIFIED` requires a captured/reconciled payment and a future entitlement bounded
by the configured feature lifetime. Authorization or a browser return never
implies capture. A session's hosted-link expiry alone cannot infer a final
payment outcome. New promotion requires fresh provider authority, and the exact
session receipt is attached to the listing. Ranking/presentation stop granting
benefits after expiry, revocation or five minutes without a successful status
refresh. The worker reconciles pending and verified sessions; failed poll attempts
are scheduled separately so one failing row cannot starve a page. An older
revoked purchase cannot clear a newer purchase. Legacy premium-looking rows do
not become paid evidence. No hosted bearer URL, raw payment details or raw
provider response is persisted. Missing provider configuration fails closed for
paid changes; standard listings remain available.

Market estimates use `MARKETPLACE_VALUATION_PROVIDER_URL` and protected
`MARKETPLACE_VALUATION_PROVIDER_TOKEN_FILE`. Protected POST
`/v1/home-valuations` receives canonical `tenant_id,country,listing_id,currency`,
actual `property_type,purpose,locality,latitude,longitude,area_sq_ft,bedrooms,
amenities`, and a private `facts_digest`. It receives no seller asking amount.
The digest is also the provider idempotency key. The response must match the
canonical scope/digest/currency and contain `model_version,as_of,expires_at,
sample_count,confidence,point_amount_minor,lower_amount_minor,upper_amount_minor`.
Confidence is LOW/MEDIUM/HIGH. Evidence needs at least five comparable records,
a positive ordered range, observation within 24 hours (one minute clock-skew
allowance), and an unexpired deadline no later than 24 hours after observation.
The backend applies the same fail-closed validation to all provider adapters.

`GET /v1/homes/listings/{listing_id}/valuation` requests or reuses a current
estimate after normal listing-read authorization. A per-property advisory lock
prevents parallel lookups, and a private facts-bound cache cannot survive a
property change or evidence expiry. The property digest and precise facts are
never copied into the public estimate. An unconfigured provider, outage,
context mismatch, stale data or insufficient evidence returns UNAVAILABLE
without money fields. It never substitutes asking-price arithmetic for market
value. The legacy `/estimate` route returns 200 only when actual provider data
can satisfy its required money/version/per-area shape; otherwise it returns 503.
Listings retain the required legacy `estimate` key as null when no honest legacy
value exists, and add `valuation` for explicit availability. Mobile prefers the
additive valuation payload and uses the new endpoint. Mobile distinguishes unavailable, explicit synthetic fixtures and actual
provider evidence, showing amount/range, observation date, comparable-record
count and confidence. Request/refresh is an explicit detail action. Old
indicative database values project unavailable until replaced by valid evidence.

Local HTTP fakes, race tests, isolated PostgreSQL and pinned Flutter tests cover
wrong owner/scope, unpaid purchases, capture, idempotency, revocation, immutable
receipts, property facts, stale/weak/outage estimates and real UI resumption.
Live catalog/payment settlement, valuation data quality and hosted-page/device
acceptance remain environment-specific release evidence; tests do not contact
paid providers or manufacture captured payments.

## Intentional embedded projection migration

The additive `/valuation` endpoint and the legacy `/estimate` endpoint have
separate contracts. `/estimate` still returns its required legacy money shape
on 200 and explicitly returns 503 when that shape cannot be supported honestly.

The containing listing projection is an intentional migration in this unreleased
paired codebase: `estimate` remains present but becomes null when evidence is
unavailable, and `valuation` carries the explicit status. An older strict client
that assumes every embedded estimate contains money will not accept null. A
required-property compatibility check passing does not establish compatibility
with that client. Deploy the paired mobile parser (which prefers `valuation`)
with this API change before activation; record this projection migration in the
production readiness tracker. If a released external client must be supported,
introduce explicit projection version/Accept negotiation first rather than
claiming this response widening is backward compatible. Never restore fabricated
money to satisfy a legacy parser.
