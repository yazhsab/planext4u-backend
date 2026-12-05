# Account erasure policy and hold registry

The registry is a control plane for retention review. It publishes metadata and
shows which reviewed field groups are held, marked for retention, or require
review. Admin Web links to **Data erasure** when the registry is enabled and the
session has Program Setup Read. Optional identity and private media assessments
supplement the registry with observations from those owners. The preview
authorizes review only.

Apply the additive `configuration/000017_erasure_policy_registry` migration
before enabling `DATA_ERASURE_REGISTRY_ENABLED=true` on the admin service. The
default is off. There are no seed policies, holds, evidence records or retention
periods. Only the admin runtime has registry write grants. The history is
append-only; the mutable head can only change its revision.

Administrators with Program Setup Read and the policy capability can read
`GET /admin/api/v1/policies/data-erasure`. The default scope is the session
country. Use `?jurisdiction=GLOBAL` for account-wide field groups if the
administrator has an explicit managed global grant in both IN and NG.
`POST /admin/api/v1/policies/data-erasure/preview` takes
`{"jurisdiction":"IN","subject_id":"opaque-account-id"}` with a valid origin,
CSRF token and fresh MFA. It is read-only and does not echo the subject ID.
The Admin Web preview clears the account identifier on submission and clears
results when changing scope, navigating away, or selecting Clear preview.
The result always has `execution_enabled: false`. The initial catalog covers
reviewed field groups. A registry-only result has `source_facts: "NOT_CHECKED"`.

To include the identity source, apply `identity/000019_deletion_history_lookup`,
set `IDENTITY_ERASURE_ASSESSMENT_ENABLED=true` on identity, and configure
`IDENTITY_ERASURE_ASSESSMENT_BASE_URL` on admin.
Both services need `IDENTITY_ERASURE_ASSESSMENT_HMAC_KEY_FILE` pointing to
the same dedicated private file containing 32–64 raw bytes. Admin requires an
HTTPS origin outside development. The identity route is internal and uses
request and response proofs. Admin checks live authority again after receiving
the observation.

An observed identity source includes `identity_source_assessment` with the
owner database observation time. Country previews include session history
for the selected country. Global previews include account deletion lifecycle
and the presence of profile, provider binding and consent evidence rows.
`COMPLETED` refers to the request lifecycle. Source outages return
`UNAVAILABLE` alongside the registry findings.

To include private media, enable the media owner with
`MEDIA_ERASURE_ASSESSMENT_ENABLED=true` and an explicit
`MEDIA_ERASURE_ASSESSMENT_SCOPES_JSON` tenant and country allowlist. Admin uses
`MEDIA_ERASURE_ASSESSMENT_BASE_URL`. Mount the same dedicated
`MEDIA_ERASURE_ASSESSMENT_HMAC_KEY_FILE` in both services, with a separate key
from identity. See the [media owner contract](../../internal/media/ERASURE_ASSESSMENT.md)
for the read-only database and storage permissions. The country preview can
include current private asset rows, cleanup status, and sampled current-object
observations from the selected tenant and country. It returns counts without
identifiers. Object storage outages preserve the database observation and mark
unverified objects accordingly. An empty inventory or a missing current object
does not verify physical deletion, previous versions, or evidence in other
services. Global previews do not query media. If one owner is unavailable, the
other observation can still be shown. Any owner observation makes the result
`source_facts: "PARTIAL"`; administrative access is checked again before release.

Changes go through the existing admin operations endpoint with
`domain: "POLICY"`. Every command includes a jurisdiction and an
`expected_revision` (zero for creation). Program Setup Publish, fresh MFA and
a different current approver are required. Both actors must have managed
authority in both countries for a global change. Approval, the new registry
revision, and the approval audit event commit in one PostgreSQL transaction.

| Action | Target and additional payload |
| --- | --- |
| `REGISTER_ERASURE_EVIDENCE` | New UUID; `reference` (opaque UUID) and `sha256` (lowercase hex). |
| `REVOKE_ERASURE_EVIDENCE` | Existing evidence UUID and its current revision. |
| `PUBLISH_ERASURE_POLICY` | `account-erasure`, current `catalog_fingerprint`, scope-matched active `evidence_id` and `rules`. Each rule has a catalog `field_id`, trigger `EFFECTIVE_ACCOUNT_DELETION`, and decision. `ERASE` is accepted for global `notification.preferences` and for country-scoped `transaction.saved_addresses` and `media.private_assets`. The country rules require an explicit integer `retention_days` from 0 to 36,500. |
| `REVOKE_ERASURE_POLICY` | `account-erasure` and its current revision. |
| `PLACE_ERASURE_HOLD` | New hold UUID; opaque `subject_id`, `field_id` (or `*`), active `evidence_id`, and a `reason_code` of `LEGAL_REVIEW`, `SECURITY_REVIEW`, `FINANCIAL_RECONCILIATION`, or `OPERATIONS_REVIEW`. |
| `RELEASE_ERASURE_HOLD` | Existing hold UUID, its current revision, and a different active scope-matched `evidence_id` for the release. |
| `ERASE_NOTIFICATION_PREFERENCES` | Exact opaque account ID, `jurisdiction: "GLOBAL"`, the current policy `expected_revision`, and its current `evidence_id`. Requires separate execution configuration. A different globally authorized administrator approves through Operations. |
| `ERASE_SAVED_ADDRESSES` | Exact customer UUID, selected country `jurisdiction`, the current policy `expected_revision` and its `evidence_id`. A different managed country administrator approves through Operations. |
| `ERASE_PRIVATE_MEDIA_VERSIONS` | Exact opaque account ID, selected country `jurisdiction`, the current policy `expected_revision` and its `evidence_id`. A different managed country administrator approves through Operations and the worker reports completion separately. |

Only opaque references and hashes belong in the registry. The independent
platform approval records review of the reference; it does not authenticate a
legal approval, verify an external document, or authorize a retention period.
Do not place document text, private narratives, or external access URLs in
operation payloads or reasons. Revoking a policy reference returns its rules
to review; revoking evidence never releases a hold. A global `*` hold affects
all country previews for the exact account. A country hold cannot act on an
account-wide field. No hold auto-releases.

## Executable notification preference erasure

Keep `DATA_ERASURE_NOTIFICATION_PREFERENCES_ENABLED` off until the separately
reviewed retention evidence and restore controls are in place. The flag also
requires `DATA_ERASURE_REGISTRY_ENABLED=true` and the four source authority
migrations (`configuration/000019`, `admin/000003`, `identity/000020`, and
`notification/000006`). The service configuration and approved policy are
separate gates. The UI only offers the exact global request when configured and
the policy evidence is current. This workflow never changes consent evidence,
delivery or provider receipts, devices, balances, other account records, or the
account deletion request status.

Use the same correlation ID to retry a submission and the same operation ID and
revision to recover an approval acknowledgement. The owner verifies an exact
independent admin approval and its audit event, the current policy and evidence
revision, the absence of a field hold or any applicable country/global wildcard
hold, and effective account deletion under the identity owner’s clock and lock.
The approval, audit event, physical preference-row removal and immutable
source receipt commit together. New writes for the same account are rejected.
A lost acknowledgement does not execute a second time. A denial leaves the
proposal pending with no preference changes or approval receipt.

On restore, keep services offline. Recover `notification.preference_erasure_receipts`
from an independently protected current backup or change stream before serving
an older database. Reconcile the exact retained receipts against the restored
database, then invoke `notification.reapply_restored_preference_erasure` as the
notification owner with each retained tenant, subject, and change ID. Verify
that no preference row remains for those receipts. The helper can only remove
preferences covered by an existing exact receipt; it cannot generate authority
or change receipt history. Without the current independent receipt history, an
older backup cannot establish that erasure decisions were preserved. Restored
rows covered by a present receipt are not returned by the preference repository.

## Country-scoped saved address and private media erasure

The two request flags are `DATA_ERASURE_SAVED_ADDRESSES_ENABLED` and
`DATA_ERASURE_PRIVATE_MEDIA_VERSIONS_ENABLED`. They default off and require the
enabled registry and source migrations. Publish the approved retention period
and evidence for the relevant country before requesting erasure. Both owners
require effective account deletion, completed export artifact cleanup, and no
applicable country field hold or country/global wildcard hold. A new approval
does not supersede a hold or remove a required owner record.

Saved-address execution covers eligible address-book rows, their create and
update replay bodies, and matching expired standard checkout quotes and quote
replays. Quote redaction removes the address object while preserving pricing
and tax terms. For proven closed catalog purchases, the owner can erase
separable saved-address copies and independently unused expired checkout quotes.
It retains the purchased quote, placement replay, order and delivery evidence.
For fully paid bookings, the Booking and Payment owners prove the exact
completed service, frozen purchase terms, provider completion evidence,
verified captures, and acknowledged payment outcomes. An advance booking
can qualify with one settled balance intent matching its original terms.
The closure check uses the balance recovery lock. Reviewed deposits paid
with reward points and a hosted payment also need the Wallet owner's exact
unreversed debit and original purchase authorization. Erasure leaves the
booked destination, booking replays, and financial and service evidence intact.
A dispute, unmatched replay, unresolved balance or payment outcome, or
unproven tender blocks saved-address erasure. Reviewed Cash Wallet payments
require the original committed reservation, its deadline-bound debit, and
a reconciled funding pool. A wallet-only booking also needs its exact
zero-amount Payment marker. The marker confirms the booking command.
Any positive points and Cash Wallet amounts still require their independent
debit evidence. A wallet-funded advance requires an independently verified
hosted final balance. Geographic and routing dependencies still apply.

The Cash Wallet owner evaluates complete bounded account history and validates
each credited top-up against an acknowledged hosted capture. Refunded funding,
unresolved top-ups, debt, and histories that exceed the proof bound require
separate reconciliation. A refund tied to the booking's debit blocks the
booking erasure. Cash Wallet closure records preserve the original
reservation and debit references across restore.

The Payment service records immutable typed evidence from a verified native
capture or an authenticated provider lookup. The same transaction writes the
next payment outcome. The newest generation must be acknowledged before
the erasure can use that evidence. Older advance and mixed-tender payments
need a fresh authenticated provider reconciliation when the typed evidence is
absent. Previously recorded full-payment booking restore digests retain their
original verification path.

Operations reads a metadata-only receipt for the approved change in the
current tenant and country. `ERASED_RETAINING_HISTORY` records that required
purchase evidence was preserved. `ERASED` records the standalone outcome.
The immutable receipt suppresses address-book and checkout quote reads if an
older row is restored with a current receipt. Commerce migration 16 also
records an immutable restore manifest in the erasure transaction. It retains
only exact address and quote IDs and replay locators derived from the original
command identity. It holds no address bodies or request content.

Keep services offline during restore. Recover both
`commerce.saved_address_erasure_receipts` and
`commerce.saved_address_restore_manifests` from independently protected
current history. Import the exact receipts with the privileged backup role
before switching to the Commerce owner role. A receipt for retained booking
history carries a digest of the exact Booking owner proof. Restore must
reproduce that proof, which requires recovering the current Booking and
Payment evidence before replaying erasure. New retained product receipts bind
one exact closed history across Commerce, Ordering, Payment and Fulfillment.
The product path covers single-merchant standard orders with exact
acknowledged platform-rider delivery. Positive hosted payments require a typed
Razorpay or Paystack capture and an acknowledged payment outcome. Orders with
reward points require the original deadline-bound Wallet consent and
unreversed credit allocations. Orders with Cash Wallet money also require the
original deadline-bound reservation and debit, conserved item and fee
allocations, and acknowledged hosted funding for the reconciled Wallet pool.
The tender components must match the frozen checkout price. An order fully
funded by points, Cash Wallet money, or both uses the exact zero-value Payment
marker and the corresponding deadline-bound Wallet proofs.
The original purchase, purchased quote, placement replay and delivery evidence
stay available. Multi-merchant proof requires exact delivery for every
shipment. It supports positive hosted tender with optional points and orders
fully funded by points with a verified zero-value Payment marker. Multi-merchant
Cash Wallet orders also require exact per-unit allocations and each merchant's
fee share to reproduce the original debit. Cash quotes without exact purchase
linkage, carrier-only delivery, unsupported legacy evidence, and governed
quick-commerce routing remain blocked.
Previously committed product receipts keep their original restore path and
digest.

Restore reapplication for a new product receipt requires the original exact
closure digest, the same current policy revision and evidence, and cleared
country and global holds. Recover the original owner histories and hold
authority before reapplying the manifest. As `planext4u_commerce_owner`, call
`commerce.reapply_restored_saved_address_erasure(tenant, country, subject, change)`
in a read-committed transaction for each exact receipt. `VERIFIED` means the
scoped restore reconciled with the original cutoff and manifest. It preserves
purchase and delivery evidence. The command is safe to repeat after a lost
response. A result of `BLOCKED` or `MANIFEST_UNAVAILABLE` requires independent
reconciliation before serving the restored scope. Receipts issued before
migration 16 lack the exact restore manifest. Backup and WAL retention must
preserve the current receipt history.

Private media approval freezes eligible restricted identity document uploads
that never reached processing. This includes initial uploads and uploads whose
first lifecycle transition was expiration. It queues exact-key version
deletion after the upload drain.
Operations exposes the selected country's owner job status separately from
approval. Only `VERIFIED` means the recorded eligible keys were confirmed empty.
The separate ready identity document action freezes eligible unreferenced
originals after verifying both vendor and rider owner evidence, including
retained command replays. It uses the current retention and hold checks and
cannot be substituted for an earlier upload or expiration approval. The
processed namespace preview gives bounded, read-only original and derivative
counts. Physical erasure of derived, resource-bound and other private media
requires further owner and provider proof. See
[the media worker requirements](../../internal/media/PRIVATE_MEDIA_ERASURE.md).

Run the focused PostgreSQL gate with the local test DSN configured as
`AUTHORITY_DATABASE_TEST_URL`:
`python3 scripts/verify-authority-integration.py --case ERASURE_REGISTRY --case IDENTITY_ERASURE_ASSESSMENT --case MEDIA_ERASURE_ASSESSMENT --case NOTIFICATION_PREFERENCE_ERASURE --case ADDRESS_RETENTION --case SAVED_ADDRESS_ERASURE --case PRIVATE_MEDIA_ERASURE --case PRIVATE_MEDIA_EXPIRED_ERASURE --case SCOPED_ERASURE_ADMIN`.
The runner creates and removes a separate disposable database.
