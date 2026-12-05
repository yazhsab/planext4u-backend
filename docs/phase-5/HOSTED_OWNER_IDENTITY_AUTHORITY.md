# Hosted owner identity authority

The Homes owner identity flow uses a configured hosted identity-verification
bridge. Identity documents are collected by that provider. The public app sends
only a legal name; a client boolean or caller-supplied subject/provider outcome
cannot grant verification. This establishes the publisher's verified identity;
property details and title records require their own authoritative evidence.

Public customer routes:

- `POST /v1/homes/owner-verifications` accepts `{legal_name}` with a stable
  `Idempotency-Key` of 16–128 safe characters.
- `GET /v1/homes/owner-verifications/current` resumes the latest owned session.
- `POST /v1/homes/owner-verifications/{session_id}/refresh` accepts exactly `{}`.

Responses contain only `{id,status,continue_url?,expires_at,verified_until?,
reference?,updated_at}` and use `Cache-Control: no-store`. A hosted browser
return is navigation only. Clients refresh the session and use `VERIFIED` only
after the backend confirms the provider attestation. Session creation is bound
to tenant/country/customer and the normalized legal-name fingerprint; changing
the name under the same command key conflicts. Provider starts use the stable
session UUID as their own idempotency key.

The transaction runtime supplies `OWNER_VERIFICATION_PROVIDER_URL`, the protected
`OWNER_VERIFICATION_PROVIDER_TOKEN_FILE`, `OWNER_VERIFICATION_RETURN_URL`, and an
exact `OWNER_VERIFICATION_HOSTED_HOSTS` allowlist. The bridge uses HTTPS outside
explicit local development; the browser destination always requires HTTPS.
Redirects are never followed and only exact configured hosted authorities are
accepted. Missing provider configuration fails closed for new verification.

The server-to-server bridge accepts POST `/v1/owner-verifications` containing
`session_id,tenant_id,country,subject_id,legal_name,return_url`. POST
`/v1/owner-verifications/resolve` contains the same canonical scope/session plus
the stored `provider_id`; it can resolve by session reference after a lost start
response. Both endpoints return strict bounded JSON with `provider_id,session_id,
tenant_id,country,subject_id,status,expires_at`, optional `continue_url`, and for a
verified result `verified_until,attestation_reference,legal_name,name_matched`.
Unexpected fields, oversized responses and any scope/provider/session mismatch
are rejected. A verified result requires an exact normalized name match, an
opaque attestation reference and a future validity deadline of at most 365 days.
The 30-minute hosted-session lifetime cannot be extended by the provider.

The database stores a name fingerprint, opaque provider/session/attestation
references, status and timestamps. It stores no raw names, identity documents,
extracted identity fields, hosted bearer URLs or raw provider response bodies.
A trusted verified outcome updates the session and canonical
`local_verticals.owner_verifications` record in one transaction. Provider-backed
records carry `provider_session_id` and no invented human verifier identity.
Older sessions cannot replace a newer session's attestation or revoke it.

`Reconcile(ctx,limit)` observes pending outcomes and later revocations without an
app request. Poll attempts are recorded before network I/O so one failed session
does not occupy every worker page. A session is retried at most once a minute by
the worker; operations are bounded to 30 seconds. `Expire(ctx,limit)` expires
sessions and canonical verification deadlines without contacting a provider.
Homes publication, public listing reads/search, inquiries/visits and private home
media resolution check current verified status and `valid_until` directly;
cleanup timing cannot extend access. Public home image capabilities cannot
outlive the owner's verification deadline.

Migration local_verticals/5 adds the hosted-session/event records and explicit
validity. It does not manufacture validity for historical `VERIFIED` rows with
no deadline. Those rows require a fresh authoritative attestation before public
use. Rollback refuses to discard hosted attestation history or expiry decisions.
Apply this migration before deploying the runtime and complete the provider
bridge configuration before enabling hosted verification in an environment.

Unit/race, fake HTTP and isolated PostgreSQL tests cover command replay, name and
scope mismatch, hosted URL/redirect/JSON boundaries, raw-data minimization,
atomic publication authorization, restart, renewal/revocation races, background
revocation, expiry before cleanup, unsupported legacy evidence and rollback
guards. The PostgreSQL suite uses `OWNER_VERIFICATION_DATABASE_TEST_URL` and a
dedicated disposable database. Real provider identity checks, privacy review,
allowlisted hosted-page return and device acceptance remain deployment evidence.
