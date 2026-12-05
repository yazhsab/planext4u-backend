# Verified geographic advertising revenue

This owner boundary attributes independently verified net advertising cash
to postal codes. The local schema-344 backend includes its franchise consumer in
costs, period close, statement reconciliation and payout preflight. The Admin
workflow supports governed proposals, independent approval, current cash checks
and bounded history. Execution remains disabled pending real source acceptance.
See [the consumer workflow](../franchise/ADVERTISING_REVENUE.md).
Source candidate 346 extends this boundary to India netted deposits; that
candidate has not yet replaced the running backend.

AdMob's reporting dimensions include country, with no postal-code dimension.
See [Google's documented dimensions](https://developers.google.com/admob/api/v1/report-metrics-dimensions).
A country report or an anonymous mobile diagnostic cannot establish a pincode's
actual earnings. The separate geographic authority must derive its final receipt
from independently verified geographic revenue records and correlate them to the
exact original remittance, bank credit and every settled cash debit.

The evidence reader uses three distinct authority IDs, HMAC keys and production
hostnames. It retains only the geographic authority's key. Constructors perform
no network I/O. The signed request, deadline, nonce, response proof and HTTP
restrictions are the existing advertising cash protocol. The geographic response
has a separate fixed path/status and a 16 MiB bound. Two concurrent proof lookups
bound memory, and queued lookups honor caller cancellation. A receipt can cover
up to 100,000 postal lines; national attribution is not truncated to one UI page. Original cash lookup responses
retain their existing 4 KiB limit.

`Service.Apply` requires a current authorization guard and approval finalizer.
Both run on the mutation transaction. The remote lookup occurs after releasing
the preflight connection. A scoped franchise lock serializes allocation changes
and cash credits/debits with future franchise reservations. Concurrent exact
requests produce one allocation; replay still requires current authorization and
can recover during a source outage. Changed requests and reused source references
are rejected. This guard is a required integration boundary; it does not itself
implement administrative sessions, policy or fresh MFA.

Configuration migration 25 creates immutable allocation history and private
source identities and current heads. The runtime cannot rewrite those heads or
identities. Database checks correlate the exact current credit and debit set,
conserve the remaining cash, reject future finalized evidence and retain prior
postal identities. Removing revenue from a previously included postal code needs
an explicit zero line. Reapproval preserves the source UUID and first registered
recognition time. A later cash debit invalidates all current postal lines until
independently reapproved. An unattributed credit remains explicitly ineligible.

The owner projection is `configuration.advertising_geographic_revenue_sources`.
It exposes one placeholder for an unattributed credit or the current postal
allocations, their stable UUIDs and immutable authority snapshots. The franchise
consumer must include incomplete sources in its close and reconciliation checks;
it must not treat missing attribution as platform income. Negative settled debits,
split credits and taxes remain distinct accounting facts. Candidate 346 adds
an optional exact recovery witness for deductions from a later India deposit,
as specified in [the evidence protocol](../adcashevidence/README.md#governed-netting-and-geographic-recognition-source-candidate-346).
The geographic owner validates that complete witness before allowing franchise
recognition; a matching balance alone cannot reauthorize a changed source.

## Admin workflow

`POLICY / ATTRIBUTE_AD_GEOGRAPHIC_REVENUE` targets the original collected cash
change ID. The submitted payload contains exactly `allocation_reference` and
`expected_revision`; revision zero requests first attribution. The evidence source
supplies amounts and postals. The server binds the configured original cash scope,
remittance/bank authority IDs and the separate geographic authority. Adding that
authority does not change an existing cash proposal's binding fingerprint.

The normal Operations approval requires another currently authorized Program
Setup publisher with fresh MFA. Permissions for both administrators and the
configured original cash scope are checked inside the allocation transaction after
remote verification and lock waits. Allocation, approval receipt and audit commit
together. A rejected proposal, policy revocation, source outage or stale cash
leaves no partial allocation. Exact committed retries recover the same receipt.

Read routes require current Program Setup Read and use the session's tenant and
selected country:

- `/admin/api/v1/advertising/geographic-allocations?original_change_id=...`
  returns current cash status and immutable allocation summaries. Use the returned
  `next_before_change_id` as `before_change_id` to read older revisions.
- `/admin/api/v1/advertising/geographic-sources?original_change_id=...&change_id=...`
  pages the exact historical postal amounts and stable franchise source UUIDs.
  Use `next_after_postal_code` as `after_postal_code` for the next page.

Both pages contain at most 50 rows. Cursors must belong to the requested original,
allocation and scope. Amounts are decimal minor-unit strings. Provider/account
references, evidence bodies and private lineage tables are not exposed. Reads use
the policy then franchise lock order and remain available with new approvals off.
Configuration 26 owns the historical line projection and its restricted read grant.

## Runtime configuration and acceptance

`ADVERTISING_GEOGRAPHIC_REVENUE_ENABLED` defaults off. Enabling requires existing
cash reconciliation plus `ADVERTISING_GEOGRAPHY_BASE_URL`,
`ADVERTISING_GEOGRAPHY_AUTHORITY_ID` and `ADVERTISING_GEOGRAPHY_HMAC_KEY_FILE`.
The geography endpoint, issuer and protected key must be independent of both
cash evidence sources. Partial settings, reused keys/issuers/production hostnames
and unsafe files reject startup. Runtime construction performs no provider I/O.
Readiness verifies current restricted schema access before serving.

The Admin receipt workspace links allocation history and postal sources to the
franchise cost workflow. A lost proposal acknowledgement retains the original
input and correlation for retry, and a mismatched response remains unresolved.
Desktop/mobile-browser gates use isolated synthetic HTTP fixtures; those are
distinct from real bank or publisher acceptance.

Before activation, validate the real independent sources and complete the paired
laptop rollout. Future-deposit netting, split deposits and separate tax/fee
accounting remain distinct workflows. Do not infer approval or create demonstration
earnings at startup.
