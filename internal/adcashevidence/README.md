# Advertising cash evidence

The admin runtime can read two independent sources for cash reconciliation. The remittance authority verifies a final issued payment from the advertising publisher’s remittance record. The bank movement authority verifies a settled incoming credit in the configured settlement account and independently correlates the credit to that payment. AdMob report estimates, finalized monthly earnings, payment schedules, and advertising diagnostics are outside this protocol.

Deploy operator-managed read-only bridges for these sources. Use separate authority IDs and independently generated 32–64 byte HMAC keys. Grant each bridge only the source access needed for its purpose. Use a stable authority ID across key rotations. References are issued by the authority and must be canonical, immutable and unique across its scopes for the lifetime of that authority ID. Use opaque references and settlement account aliases. Keep routing numbers, bank account numbers, upstream credentials, statement contents and customer data inside the corresponding bridge.

## Endpoints

Each authority exposes a fixed path on its own configured HTTPS hostname in production. Use ASCII hostname labels, including the ASCII representation of internationalized names. The hostnames must differ even when the ports differ. Deploy the bridge processes and keys independently behind those hostnames. Development may use plaintext only on loopback. Clients connect directly to the configured origins with redirects and environment proxies disabled.

| Purpose | Method and path | Successful receipt status |
| --- | --- | --- |
| Publisher remittance | `POST /v1/advertising-cash/remittances/lookup` | `FINAL` |
| Bank movement | `POST /v1/advertising-cash/bank-movements/lookup` | `SETTLED_CREDIT` |
| Publisher adjustment | `POST /v1/advertising-cash/publisher-adjustments/lookup` | `FINAL_NEGATIVE_ADJUSTMENT` |
| Bank debit | `POST /v1/advertising-cash/bank-debits/lookup` | `SETTLED_DEBIT` |

Each request uses `application/json` and includes exactly one scope and one canonical reference.

```json
{
  "scope": {
    "tenant_id": "tenant-a",
    "country_code": "IN",
    "provider": "ADMOB",
    "publisher_id": "pub-123",
    "settlement_account_id": "settlement-alias-a"
  },
  "reference": "remittance-204",
  "authority_id": "publisher-remittances",
  "nonce": "00112233445566778899aabbccddeeff",
  "issued_at_ms": 1763670000000,
  "deadline_ms": 1763670004000
}
```

Authorize the exact scope against the bridge’s source registrations before lookup. Scope fields and the opaque reference must match canonical source metadata. Use exact matches without trimming, normalization, broad search or case folding. IDs and references match `[A-Za-z0-9][A-Za-z0-9._:-]{0,127}`. Country and currency use two and three uppercase ASCII letters respectively. An authority must derive receipt data from its independent source, including the bank authority’s remittance correlation. The caller does not supply amounts, currencies, dates, statuses or a bank credit’s remittance link.

Successful responses use `200 application/json`. Include the source observation time, the status, and the receipt as shown below. The remittance time comes from the final issued payment record. The bank response uses `settled_at` in place of `finalized_at` and adds `remittance_authority_id` and `remittance_reference` inside the receipt. The movement must be a settled incoming credit with no known reversal at the observation time.

```json
{
  "status": "FINAL",
  "observed_at": "2025-11-20T20:20:00.501Z",
  "receipt": {
    "scope": {
      "tenant_id": "tenant-a",
      "country_code": "IN",
      "provider": "ADMOB",
      "publisher_id": "pub-123",
      "settlement_account_id": "settlement-alias-a"
    },
    "authority_id": "publisher-remittances",
    "reference": "remittance-204",
    "currency": "INR",
    "amount_minor": 195032,
    "finalized_at": "2025-11-20T08:15:00Z"
  }
}
```

Use positive signed 64-bit integer minor units and RFC 3339 timestamps. The effective timestamp must be at or before observation. The client normalizes effective timestamps to UTC and computes a stable evidence fingerprint from the authenticated receipt fields and status. Lookup timing and the nonce are excluded from that fingerprint. Grouped credits, currency conversions, deductions and split credits require a separate accounting flow.

## Negative cash adjustments

The same publisher authority reads a final issued negative cash adjustment on its dedicated path. Its receipt has the remittance fields plus `original_remittance_reference`, the exact reference of the original issued payment from the same authority. The same bank authority reads a settled outgoing debit with no known reversal on its dedicated path. Its receipt has the bank movement fields plus `original_bank_movement_reference`, the exact reference of the original settled credit from the same authority. The bank authority independently establishes both that original link and the `remittance_authority_id` and `remittance_reference` of the new publisher adjustment.

Use positive `amount_minor` magnitudes for both receipts. The dedicated statuses carry the negative cash direction. Each original reference must differ from its current reference within that authority. The fingerprints include the original links. The caller correlates the pair with an existing cash receipt before posting an accounting adjustment. Corrections to reported earnings, pending debits, and generic balance decreases do not establish settled adjustment evidence.

## Authentication and failure handling

Include exactly one `X-P4U-Ad-Cash-Proof` header with a lower-case hexadecimal HMAC-SHA256 result. Compute the MAC over the UTF-8 bytes of the following newline-delimited strings, with no final newline. Hash the exact body bytes with SHA-256 and encode that digest as lower-case hexadecimal.

```text
p4u-advertising-cash-request-v1
POST
<exact path>
<configured authority ID>
<body SHA-256>
```

```text
p4u-advertising-cash-response-v1
<verified request proof>
<decimal HTTP response status>
<body SHA-256>
```

Bound requests and responses to 4 KiB, compare proofs in constant time, and reject duplicate proof headers, unknown fields and extra JSON values. Verify the request’s authority, method, path, nonce, and timing before consulting the source. The nonce is 16 random bytes encoded as lower-case hexadecimal. The deadline must be after issuance and within four seconds of it. Reject expired requests and issuance more than one second ahead of the bridge clock. Use that deadline for source lookup and sign the result for that exact request. These are read-only lookups, so repeating a fresh request performs only another read. Each new client request has a new nonce, so responses captured for previous requests cannot be reused.

Set `observed_at` to when the source fact was verified for the request. The client allows one second of clock skew at both ends of the request window. The ledger separately requires the effective remittance and bank settlement timestamps to be at or before the database recording time. The receipt’s original payment or settlement timestamp may be historical. A source outage, stale observation, malformed reply or signature failure makes the lookup unavailable.

Return a signed empty `403` for denied scope and a signed empty `404` when an authorized lookup has no eligible receipt. Return a signed empty `503` on upstream failure. Use `Cache-Control: no-store`. Keep source responses and credentials out of errors and logs. The client attempts each lookup once and requires current evidence from the configured authority.

## Independently verified geographic allocation

The staged geographic reader uses `POST
/v1/advertising-cash/geographic-allocations/lookup` on a third independently
operated origin. Its authority ID, dedicated key and production hostname must
differ from both cash authorities. The lookup request and proof headers use the
same protocol above. The response status is
`FINAL_GEOGRAPHIC_REVENUE_ALLOCATION`; its body is bounded to 16 MiB.

Its `receipt` contains `scope`, `authority_id`, `reference`,
`basis: "VERIFIED_GEOGRAPHIC_REVENUE"`, an opaque `basis_reference`, `currency`,
`original`, `adjustments`, `net_amount_minor`, `lines` and `finalized_at`.
`original` identifies the exact remittance and bank credit using
`remittance_authority_id`, `remittance_reference`, `bank_authority_id`,
`bank_movement_reference` and positive `amount_minor`. Each of up to 50
`adjustments` uses those same fields for one separately settled debit. Empty
adjustments are encoded as `[]`. An estimated correction or deduction from a
future payment does not establish such a debit.

Each of 1–100,000 `lines` contains only a numeric `postal_code` of 4–10 digits and a
nonnegative integer `amount_minor`. Postal codes and issuer references cannot
repeat. The line sum must equal the original credit less all listed settled
debits, without rounding loss. A fully debited receipt may retain explicit zero
postal lines. The finalized time must cover all claimed cash movements; the
ledger also checks it against current database time and its entire debit set.

The reader verifies scope, source IDs, nonce binding, fresh observation and exact
integer conservation. It sorts postal lines and debit references before computing
the stable evidence fingerprint, so harmless ordering or timezone differences do
not change the financial facts. It excludes nonce and observation time from that
fingerprint. The request/response protocol conveys no bank account numbers or
individual customer location history. See [the geographic ledger](../adgeography/README.md)
for the remaining consumer and approval integration.

## India deductions recovered from a later deposit: source candidate 345

The publisher lookup `POST /v1/advertising-cash/netted-remittances/lookup`
returns `FINAL_NETTED_REMITTANCE` with `scope`, `authority_id`, `reference`,
`currency`, `amount_minor`, `gross_amount_minor`, `deductions` and `finalized_at`.
It uses the existing signed request/response protocol with its own path binding,
a 64 KiB response limit and at most 50 deductions. This source accepts IN/INR.
The ordinary cash and separately settled debit formats retain their old hashes.

`amount_minor` is positive actual incoming cash. Each deduction has an
`original_remittance_reference`, its own `reference`, a positive `amount_minor`
and `finalized_at`. All deductions must already be final by the remittance's
finalization. Their exact integer sum plus incoming cash must equal gross.
References cannot reuse the new remittance, an original remittance or another
deduction. Multiple distinct corrections may concern the same original receipt.
Fees, tax withholding, split credits and zero-cash settlements need their own
evidence; this format does not infer them from a residual difference.

The normal independent bank-credit lookup must match the net cash, currency,
publisher authority and new remittance reference. For example, 120,000 paise
gross less 50,000 paise of earlier corrections requires an actual 70,000-paise
incoming credit. A 120,000-paise bank credit cannot authorize that netting.
Both lookups retain current nonce, deadline, signature, issuer and scope checks.
The retained publisher hash canonicalizes ordering and UTC timestamps, and
excludes observation timing. Its format has an independently calculated vector.

`adreconciliation.Service.ApplyNettedDeposit` requires an authorization guard
and approval finalizer, reads external evidence outside owner transactions, and
commits the net bank credit, recoveries and approval atomically. Original cash
receipts remain immutable. Configuration 27 reduces the earlier receipts'
remaining balances and increases the new receipt's accounting basis by exactly
the same amount. No bank-debit row is created. A deferred constraint rejects a
marked credit without matching final netting evidence. Global issuer-reference
claims prevent a correction being consumed again or also recorded as a settled
debit. Current grants and all eight netting fences are checked before new writes.
Exact committed retries retain current authorization and work during a source
outage. Downgrade refuses netting history; unused downgrade/re-upgrade is tested.

The signed JSON retains its full timestamp precision. SQL compares its timestamp
to pgx's microsecond encoding by truncating extra fractional digits before parsing;
the regression reproduces PostgreSQL text-parser rounding without this step.

This accounting foundation is extended by source candidate 346 below. The
laptop backend remains on schema 344 until the complete release gate passes.
No live cash or payout setting is enabled by either candidate.

## Governed netting and geographic recognition: source candidate 346

`ADVERTISING_CASH_NETTING_ENABLED` defaults off, requires the complete ordinary
cash configuration, and enables proposals only for IN. The normal privileged
operation is `POLICY / RECONCILE_AD_CASH_NETTING`, targeting
`advertising-cash-receipt`. Input contains exactly `remittance_reference` and
`bank_movement_reference`; amounts, correction lists and currencies come from
the independent sources. The server binds the current account and authorities.
Approval requires a different administrator, fresh MFA and current Program
Setup publication authority for both administrators. The netting, approval and
audit commit together. A lost acknowledgement uses the original command and
correlation; an exact committed approval can recover while sources are down.

Current Program Setup readers can page immutable, redacted history at
`GET /admin/api/v1/advertising/cash-netting-history`, with `receipt_change_id`,
`direction=INCOMING|OUTGOING` and optional `before_id`. Incoming history lists
corrections recovered by that deposit; outgoing history lists corrections later
recovered from that receipt. Pages have at most 50 rows and a scoped opaque
cursor. Historical reads remain available with new proposals disabled. The
response excludes publisher correction references, settlement account aliases
and raw signed evidence.

Configuration 28 binds every incoming and outgoing recovery into the independent
geographic proof. The optional `netting` object contains `incoming` and
`outgoing` arrays. Every recovery carries the later actual `deposit` CashSource,
`remittance_evidence_sha256`, `bank_evidence_sha256`,
`original_remittance_reference`, `reference`, `amount_minor`, and three integer
UTC epoch microsecond fields: `finalized_at_us`, `deposit_finalized_at_us`,
`deposit_settled_at_us`. The proof's original receipt stays the actual bank cash.
Its net amount equals original cash plus incoming recoveries, less separately
settled debits and outgoing recoveries. Postal lines conserve that exact amount.
An ordinary receipt omits `netting`, preserving its old fingerprint.

The geographic authority must establish these facts from independent accounting
records. The owner compares the complete witness against both signed netting
claims and their immutable derived lineage. A right amount with different bank
evidence is rejected. Missing lineage, unbound recoveries or a changed witness
invalidates geographic and franchise eligibility, even if the net amount happens
to be unchanged. Existing postal source identities and recognition dates remain
stable. Franchise reapproval requires current cost revisions and reversal of an
already posted statement. Paid amounts remain bank facts; later reductions
retain payout debt and cannot authorize another transfer.

The optional object is bounded to 50 incoming and 10,000 outgoing recoveries;
oversized or incomplete owner facts remain ineligible. Migration 28 refuses
downgrade after a geographic proof has used netting. An unused downgrade restores
the protective schema-345 projection. Zero-cash settlements, split bank credits,
separate fees/taxes and real evidence-source acceptance remain open.

## Fully offset settlements: local checkpoint 348

Two new paths distinguish a final non-cash settlement from a bank deposit:

| Purpose | Path | Final status |
| --- | --- | --- |
| Publisher settlement | `POST /v1/advertising-cash/zero-cash-settlements/lookup` | `FINAL_ZERO_CASH_SETTLEMENT` |
| Independent account acknowledgement | `POST /v1/advertising-cash/non-cash-confirmations/lookup` | `FINAL_NON_CASH_CONFIRMATION` |

Both use the existing independent origins, keys, scope authorization, nonce,
request deadline, signatures and fresh observation checks. The publisher body
has the netting fields above, but `amount_minor` must be explicitly zero and
`gross_amount_minor` must equal the positive corrections in full. Its distinct
status has a separate stable evidence fingerprint. At most 50 corrections and
64 KiB are accepted. Ordinary cash evidence still requires a positive amount.

The independent acknowledgement has `scope`, `authority_id`, `reference`,
`basis: "FULLY_OFFSET_NO_TRANSFER"`, `publisher_authority_id`,
`publisher_settlement_reference`, `publisher_evidence_sha256`, `currency`,
explicit `cash_amount_minor: 0` and `finalized_at`. It must come from an
authoritative final no-transfer settlement record, bind the exact publisher
claims, and be finalized no earlier than those claims. Its body is limited to
4 KiB. Missing/null amounts, empty statements, 404, pending observations and
unverified absence do not establish a non-cash confirmation.

Configuration 29 records these receipts in a separate append-only table. It
never inserts a zero-valued bank receipt or debit. Remaining earnings are moved
from the exact original scoped cash or non-cash sources into the new gross basis.
Later positive bank deposits may recover corrections from a non-cash source.
Global reference claims prevent reuse across every settlement type, and the sum
of all remaining accounting balances continues to equal actual collected cash.
Authorization, guarded approval finalization and ledger effects commit together;
exact concurrent retries and source outages retain the original receipt.

Configuration 30 extends the geographic proof with optional `zero_cash_original`
and `zero_cash_recoveries` fields. They identify final no-transfer confirmations
without labelling them bank movements. The recovery object has `incoming` and
`outgoing` arrays; every item carries `settlement`,
`original_remittance_reference`, `reference`, `amount_minor`, `finalized_at_us`.
The settlement has `kind: "ZERO_CASH_SETTLEMENT"`, publisher/account authority
IDs and references, both evidence hashes, `gross_amount_minor`,
`publisher_finalized_at_us`, and `account_finalized_at_us`. All three times use
integer UTC epoch microseconds. The geographic `original` is an empty-valued
CashSource for this explicit source kind. Incoming recoveries must explain the
entire gross amount; later cash/non-cash recoveries reduce it exactly. Existing
cash, debit and netting fingerprints omit the new fields and remain unchanged.

The owner correlates the complete signed and derived recovery history, preserves
postal source identities and recognition dates, and refuses stale or damaged
lineage. The current franchise projection includes every source, including an
explicit ineligible row before attribution. Unattributed non-cash earnings
cannot disappear from a period close. Downgrade refuses used ledger or
geographic history. The normal 8%/9%/7% pools and paid-debt reconciliation consume
the resulting current earnings.

The governed action is `POLICY / RECONCILE_AD_ZERO_CASH_SETTLEMENT`, targeting
`advertising-zero-cash-settlement`. It accepts only
`publisher_settlement_reference` and `account_confirmation_reference`, with a
server-bound current scope and independently approved fresh-MFA decision.
`ADVERTISING_ZERO_CASH_SETTLEMENTS_ENABLED` defaults off, requires complete cash
authority configuration, and is enabled only for IN. Startup checks its exact
restricted role and immutable ledger fences without contacting either source.

Current Program Setup readers use
`GET /admin/api/v1/advertising/zero-cash-settlements` with an optional scoped
`before_change_id`. Responses explicitly identify zero cash, gross earnings,
remaining accounting balance and publisher/confirmation dates, excluding private
references and proof bodies. The existing scoped incoming/outgoing history also
includes mixed cash/non-cash recoveries and their settlement kinds. Existing
cash-history cursor IDs and recording times remain unchanged. The Admin provides
reference-only proposals, exact uncertain retries, separate review and responsive
no-transfer cards with IST dates. Historical reads remain available with new
proposals disabled.

The paired local schema-348 backend and Admin passed complete release validation
and are installed on the laptop with execution disabled. Real India source
acceptance, split bank credits and separate fee/tax evidence remain open.

## Staged split bank credits: candidate 349

One publisher earning can be paid through 2–50 distinct issued transfers into
the configured India settlement account. This version requires a complete final
inventory, not a running subtotal. It does not support fees, withholding,
conversion or a bank credit shared by different publisher remittances.

| Authority | Read-only path | Required final status |
| --- | --- | --- |
| Publisher | `POST /v1/advertising-cash/split-remittances/lookup` | `FINAL_SPLIT_REMITTANCE` |
| Independent account | `POST /v1/advertising-cash/split-credit-confirmations/lookup` | `FINAL_SPLIT_CREDIT_CONFIRMATION` |

Both use the existing separate authority IDs/keys, signed lookup envelope,
path/nonce/deadline binding, observation window and strict JSON decoder. Each
response is bounded to 64 KiB. Scope remains exactly tenant, IN, provider,
publisher and opaque account alias; currency must be INR.

The publisher claim order is `scope`, `authority_id`, `reference`, `currency`,
`amount_minor`, `gross_amount_minor`, `transfers`, `deductions`, `finalized_at`.
Each transfer has `reference`, `amount_minor`, `issued_at`. Each deduction uses
the existing original-remittance reference, correction reference, amount and
finalization timestamp. Transfers sum to actual cash; cash plus 0–50 exact prior
corrections equals gross earnings. `deductions` must be an explicit array, even
when empty. Publisher transfer, remittance and correction identities cannot
overlap within that authority's namespace.

The independent account claim order is `scope`, `authority_id`, `reference`,
`publisher_authority_id`, `publisher_remittance_reference`,
`publisher_evidence_sha256`, `currency`, `amount_minor`, `credits`, `finalized_at`.
Each credit has `transfer_reference`, `bank_movement_reference`, `amount_minor`,
`settled_at`. It attests actual settled credits and binds the exact canonical
publisher hash. The transfer/credit mapping must be complete and one-to-one,
including each amount. A bank movement cannot appear twice or stand for the
bundle confirmation. Credit settlement cannot precede its transfer's issuance;
confirmation finality covers every settlement and the publisher's final record.

Canonical fingerprints use the existing evidence prefix with the respective
new status. Normalize timestamps to UTC; sort transfers by reference,
deductions by correction reference and credits by transfer reference. Keep all
arrays, including an empty deductions array. The individual bank credits also
retain the ordinary `SETTLED_CREDIT` fingerprint format; a synthetic aggregate
bank movement is never derived.

The staged owner ledger stores one immutable parent and separately derived
actual bank credits and prior recoveries. Global source claims prevent reuse
across ordinary cash, netting, zero-cash and split formats. Original bank facts
stay unchanged. Parent, credits, remaining capacities and the supplied approval
finalizer commit atomically. Exact replay rechecks current authority and returns
the original receipt without contacting an unavailable source. Readiness checks
the restricted runtime grants and all nine owner fences. Used history prevents
destructive downgrade.

Candidate 349 deliberately keeps split-related geographic/franchise sources
ineligible until independent geographic evidence can identify the complete
credit set. Their immutable identities and pending earnings remain visible to
period-close checks. Unrelated existing settlement proofs retain their format.
The later candidate-350 source adds geographic/franchise integration and the
governed operator workflow below. Paired activation and real India source
acceptance remain separate release gates.
The laptop remains on the accepted schema-348 release.


## Split geographic witnesses and governed operator controls: candidate 350

`split_credit_original` identifies the complete signed publisher/account pair,
actual cash, gross earnings, credit count and publisher/account finalization in
UTC epoch microseconds. `split_credit_recoveries` contains complete incoming and
outgoing correction witnesses. Compact descriptors authenticate all individual
credits through the independently reconstructed evidence hashes. PostgreSQL
correlates raw claims, derived credits and global reference occupancy before
making the source eligible. Ordinary cash and zero-cash fingerprints retain
compatibility. The historical PIN-code line reader now joins all accounting
receipt kinds, including split and zero-cash settlements.

The new action is `POLICY / RECONCILE_AD_SPLIT_CREDIT_SETTLEMENT`, targeting
`advertising-split-credit-settlement`. Proposals accept only
`publisher_remittance_reference` and `account_confirmation_reference`.
The server binds the configured scope and independent authorities; operators
cannot provide amounts, credits, deductions or bank details. Independent current
Program Setup Publish authority, fresh MFA, the unchanged proposal revision and
atomic approval/audit finalization are required. An evidence read releases the
preflight connection. Permission withdrawal or rejection during the lookup
prevents any owner effect. Exact accepted retry requires no new provider read.

`ADVERTISING_SPLIT_CREDIT_SETTLEMENTS_ENABLED` defaults off. It requires complete
ordinary cash reconciliation configuration and enables split execution only for
IN. It does not enable cash netting, zero-cash settlement or bank adjustments.
Its binding namespace is distinct; enabling it does not change earlier proposal
fingerprints. Startup verifies the restricted role, immutable source fences and
read grants without making a remote lookup.

Read-only history remains available with execution off:

- `GET /admin/api/v1/advertising/split-credit-settlements` accepts an optional
  scoped `before_change_id` and returns actual/gross/remaining INR amounts,
  credit count and finalization/confirmation/recording times.
- `GET /admin/api/v1/advertising/split-bank-credits` requires
  `settlement_change_id` and supports a scoped opaque `before_id`. Every item
  represents one actual bank credit; the account confirmation is not a bank
  movement. Opaque IDs are stable across restore and do not expose issuer refs.
- The existing incoming/outgoing recovery history includes split settlements
  under the explicit `SPLIT_CREDIT_SETTLEMENT` kind. Both ends and cursor lookup
  are scoped to the current tenant, country and settlement account.

The Admin separates actual cash from accounting earnings, exposes individual
credits and geographic/recovery history, uses IST financial dates and retains
exact uncertain proposal retries. Independent reviewers see only the two bound
references after current publication authority and fresh MFA are verified.
The complete first credit page is checked against the settlement's count and
actual amount before display. Missing or unrelated evidence is not shown as an
empty verified inventory.

These are staged local changes. The installed release is still schema 348.
Physical debit corrections against split originals, separate fee/tax evidence,
real India providers and current release acceptance remain required.
