# Hosted bank verification and onboarding

The transaction service owns authenticated vendor/rider bank sessions. Raw account
numbers and banking credentials are entered on the provider's hosted page. Mobile
apps never accept those fields; the backend request decoder rejects them. Sessions
are bound to tenant, country IN, authenticated identity, application role and the
onboarding holder name. Bank references are opaque and cannot be reused across
these boundaries. Vendor accounts currently match the registered contact name;
rider accounts match the rider's full name.

## Provider-neutral bridge contract

Configure all four settings together on transaction:

- `BANK_VERIFICATION_PROVIDER_URL`: HTTPS bridge base URL.
- `BANK_VERIFICATION_PROVIDER_TOKEN_FILE`: protected file containing bearer token.
- `BANK_VERIFICATION_RETURN_URL`: HTTPS landing page after hosted verification.
- `BANK_VERIFICATION_HOSTED_HOSTS`: comma-separated exact allowed hostnames.

`POST /v1/bank-verifications` receives `client_reference` (our session UUID),
`country`, `role`, `holder_name` and `return_url`. The bridge must treat the
`Idempotency-Key` header as stable: retry after timeout must return the same session.
`GET /v1/bank-verifications/{id}` returns authoritative current status. Both require
server bearer credentials. Redirects and unlisted hosted URL hosts are rejected.

Both responses use exactly these keys (omit unused optional fields):

```json
{
  "id": "provider-session-opaque-id",
  "client_reference": "our-session-uuid",
  "status": "PENDING",
  "continue_url": "https://verify.approved-bank-provider.example/session",
  "expires_at": "2026-11-03T12:30:00Z"
}
```

Status is `PENDING`, `VERIFIED` or `REJECTED`. Pending requires a future expiry and
HTTPS continuation URL. Verified additionally requires `name_matched: true`,
`holder_name`, `last4` (four digits), and `ifsc` (Indian IFSC). The bridge must verify
account ownership with the chosen provider and return its real attestation; it
must never derive success from a browser return alone. Our backend also compares
normalized names. Expiry cannot be more than 24 hours in the future. Unknown
response fields, including account numbers, are rejected. Responses are bounded
to 16 KiB. Provider/session binding mismatches fail closed.

To make a verified vendor or rider account usable for settlements, include the
provider-issued `destination_reference` in the `VERIFIED` response. It is a
stable, opaque beneficiary alias of 8–160 ASCII letters, digits, periods,
underscores, colons or hyphens. Keep banking credentials and account numbers
inside the provider. The backend stores this alias against the exact hosted
verification session and excludes it from every public session response.

A vendor or rider verification without a destination alias can still establish
ownership for onboarding. If the bridge adds the first alias to the original
provider session, the normal current-session read or explicit refresh binds it
to the existing onboarding reference. Once bound, subsequent verified responses
must repeat the same alias. A replacement destination requires a new hosted
verification and an approved onboarding record that binds its new public
reference. An authoritative rejection removes the existing session from payout
eligibility. Franchise verification always requires the alias.

## App and domain integration

Each role exposes start, current and refresh bank session APIs under
`/v1/{vendor|rider}/bank-verifications`. Mobile opens the hosted page in the external
browser, refreshes on return, and enables use only for a verified matching name.
Cancellation, rejection, expiry, launch failure and ambiguous timeout remain
recoverable. App restart loads the server's latest scoped session. Private document
IDs are cached encrypted under a role/tenant/country/identity namespace for seven
days; successful individual uploads survive capture interruption and restart.
Sign-out clears the cache and destroys its key.

Vendor applicants can correct business/contact details before approval. This
revision-controlled command clears documents, bank, visit and zones, records the
correction in the timeline, and restarts verification. Approved applications
cannot be changed through this command.

Vendor bank submission and rider registration/resubmission re-resolve the opaque
reference against the bridge. Final operator approval rechecks it again; vendor
finance verification and final approval require MFA. Provider success does not
skip document review, field visits, service zones or human approval. Rejected
vendor document resubmission resets previous bank, visit and zone evidence.
Rider resubmission is revision-controlled, clears review feedback, and returns the
same rider profile to KYC review. Approved riders cannot use this endpoint.

Apply platform migration 20, bankverification migrations 1–3 and fulfillment
migration 5 before starting the runtime. `migrate -service all` orders these
correctly. The schema records opaque sessions and immutable status events and
keeps hosted URLs, account numbers and provider payloads out of storage.
Existing manually configured bank references must be reverified before approval
or submission. The governed replacement flow also requires bankverification 4,
supply 8, fulfillment 25, admin 5 and identity 22. The Finance queue requires
supply 9.

## Approved vendor bank replacement

An approved vendor in India opens a new hosted verification using the exact
contact name on their approved application. They submit that verified reference
with the current application revision to
`POST /v1/vendor/bank-replacement-requests` and an idempotency key. The
application keeps its current bank until the request is approved. The vendor
can resume the request with `GET /v1/vendor/bank-replacement-requests/current`
and cancel it before approval.

Finance finds pending requests in the masked, paginated vendor bank queue and
reviews the vendor's exact proposal ID and application revision.
Two different authorized administrators with fresh MFA must request and
approve the change. The owner checks the same masked hosted evidence and
beneficiary binding under lock. Evidence must have been refreshed within 15
minutes. The vendor can refresh the exact verification session identified by
the request. A changed attestation needs a new vendor request. Review and
proposal responses omit provider IDs, bank references and beneficiary tokens.
The admin console opens the masked review from Participants or Payouts. The
second administrator reviews that proposal again from Operations. Both need
managed India scope and the relevant Policy, Partner Hub and Integration Hub
permissions.

An unresolved vendor payout prevents approval. Resolve or cancel the existing
payout through its own workflow and retry the same approval. The bank switch
and approval audit commit together. A switch updates the approved profile
revision and destination for future payouts. Existing transfer intents and
receipts retain their original destination.

`VENDOR_BANK_REPLACEMENT_ENABLED` defaults to false. Keep it disabled until
both the `admin` and `transaction` deployments have the required migrations,
the hosted provider has passed acceptance, and eligible operators have tested
the independent review. The transaction service refuses startup when this flag
is true and the hosted provider is absent. Use the same flag value across the
two services.

## Deployment acceptance

The source includes a bridge adapter, not a deployed verification provider. A real
bridge, protected credentials, allowed hosted domain and return landing page must
be provisioned before onboarding can pass bank verification. With no bridge the
bank endpoints and dependent submissions fail closed. Test provider acceptance,
revocation/name mismatch, browser return and app restart on Android/iOS before
release. The mobile contract provenance records the paired backend working tree;
pin reviewed commits for release.
