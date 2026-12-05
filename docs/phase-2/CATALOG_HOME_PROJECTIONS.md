# Catalog-read and customer-home projections

Story: `BE-P2-007`

The `catalog` read boundary provides ordered categories, item detail, category filtering, text search, opaque cursor pagination, a composed customer-home projection and consent-purpose-bound serviceability decisions. Money is integer minor units plus ISO currency. Legacy opaque media references remain additive compatibility fields, while category and item projections prefer typed media presentations with safe URLs, intrinsic dimensions, required alt text, responsive variants and nullable expiry.

The service holds bounded last-known-good projections. A dependency failure returns `STALE` only inside the configured freshness window and `DEGRADED` empty state after expiry. Responses expose projection status in both the body and `X-Projection-Status`, so clients never confuse stale data with fresh stock or availability.

Expired presentations are removed at the catalog request boundary, and unsafe
URLs are rejected when projections are stored. OpenAPI compatibility, synthetic
fixtures, cursor validation, fresh/stale/degraded transitions, search,
item/category reads, media expiry and location-purpose enforcement are
automated.

Published CMS `SERVICE_RAIL` blocks name a `collection_id`. The home boundary
resolves only matching materialized `SERVICE_COLLECTION` projections and
returns them in `service_collections`, keyed by that stable identifier. Every
service entry carries stable service/provider IDs, an optional typed media
presentation, server-owned money and localized `price_display`, a trust
summary, a bounded navigation target and serviceability computed from the
optional `postal_code` request query. The private postal-code scope remains in
the materialized catalog document and is never exposed to clients. Unknown CMS
collection IDs therefore produce no invented client content, while an absent
postal code fails closed with `serviceable: false`.

The staged geographic discovery mode uses
`CATALOG_GEOGRAPHIC_DISCOVERY_ENABLED=true` after the five Catalog reader
migrations and their source prerequisites are installed. It defaults to false.
An authenticated Customer selects an address from `GET /v1/catalog/locations`
and sends its `viewer_address_id` to Home, listing, search, suggestion, detail,
and question requests. The normal signed Gateway supplies the owner scope.
The address must have current independent geographic evidence.

With geographic discovery enabled, requests without a selected address receive
generic categories and empty vendor results with
`discovery_location_required=true`. Item details remain scoped to an eligible
listing. Each selected-location request has its own database transaction and
projection cache. All eight vendor tiers are checked before search and
pagination. Related item IDs are restricted to the visible result set. Responses
use `Cache-Control: no-store`, and an authority failure returns a retryable 503.
An exact repeated question retains its stored identifier.

Home service cards also require the current active Booking offering to match
the projected service and provider, its configured service zone, and the
provider's approved geographic reach. The scoped path verifies these facts
again on each request. Source activation, native journey qualification, and
the paired laptop rollout are tracked in
`client-review/2026-11-04/implementation/continuation/catalog-geography328`.

The 7 November Customer integration uses one saved-location context for Home,
listing, search, suggestions, details and seller questions. Changes invalidate
in-flight results and cached Home fallback. Entering Services rechecks the saved
address against Booking's current choices. The real Flutter client passed through
the normal signed Gateway and restricted PostgreSQL Catalog pool on schema 328.

That acceptance test found that filtering every service out of a collection left
an empty collection in Home. Catalog now omits it, preserving the response
contract's requirement that each returned collection contain an item. The source
geography suite also explicitly checks omission. The Customer source and widget
renders are validated; native installation and the paired laptop rollout remain
pending. See `continuation/catalog-geography328/mobile-source/validation.json`.

Google locality search can be enabled with `GOOGLE_MAPS_API_KEY_FILE`, pointing
to a protected server credential file. With systemd, use `LoadCredential` and
set the file path to `%d/google-maps-api-key`; never put the key in an app build
or URL returned to clients. An absent setting retains configured service-area
search. An invalid configured key prevents startup.

The adapter calls the official Google Geocoding HTTPS endpoint with the India
country restriction. It accepts results only with an Indian country component,
a valid six-digit pincode and valid coordinates, and returns at most ten unique
places. Responses identify Google results with `source: GOOGLE_MAPS` so the
Customer location sheet displays attribution. The search preserves the separate
serviceability and geographic eligibility checks.

Provider timeouts, quota failures and rejected requests return the sanitized,
retryable `GEOCODING_UNAVAILABLE` response (503), without provider diagnostics or
credentials. Google responses are not cached by this adapter; the endpoint sends
`Cache-Control: no-store`. Local search and existing clients remain compatible.
