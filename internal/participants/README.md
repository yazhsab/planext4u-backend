# Participant business roles and operational lifecycle

PRD §3.4 specifies Retailer Owner, Program Support, Area Sales Manager,
Distributor Sales Rep and Inventory Admin. A participant can hold several of
these descriptive job roles and exactly one assigned primary role. These values
are distinct from authentication roles, reporting titles and the administrative
permission matrix. Assigning one never inserts an identity/admin permission.

The three mutually exclusive states are ONLINE, REGISTERED and REJECTED.
The PRD's ONLINE default describes an operationally active account. Existing
unmanaged accounts retain that compatibility default only while their canonical
identity is active. A first explicit governed enrollment starts REGISTERED,
pending verification. It never silently activates a new unverified application.
A separately governed verification decision moves REGISTERED to ONLINE.
REJECTED applications must reopen REGISTERED and undergo another independent
review. Active accounts can return to REGISTERED or become REJECTED immediately.
An ONLINE decision requires an audit reference to the independent document
review. This reference is an administrative attestation, not invented bank or
external-provider proof; bank verification remains separately authenticated.

All commands use strict scoped revisions, distinct requester/approver principals
and immutable replay receipts. Production executes them through the live
administrative policy and fresh-MFA two-person workflow. Subject IDs may be
opaque identity identifiers, while tenant/country always remain explicit.
Attributes are bounded string values and metrics are explicit safe integers;
raw bank/account/token/card credentials are prohibited in custom attributes.
Tenure comes from canonical identity creation time, never an operator-supplied
age. Each status change records an immutable effective-now event; requests cannot
backdate a decision. Runtime SQL cannot rewrite/remove status events or receipts.

`NewService(pool, clock)` exposes `Apply`, `Workspace`, paginated `List`,
`History`, `Eligible`, and `WithOperational`. `WithOperational` requires a
deadline, at least two pool connections when the callback uses a repository,
and executes the callback while holding the tenant commercial-geography lock.
Lifecycle mutation lock order is commercial-geography tenant, franchise scope,
then participant scope. This serializes account rejection with new purchases,
financial reservations and a bounded notification provider dispatch.

The narrow SECURITY DEFINER function
`identity.participant_is_operational(tenant text, country text, identity text)`
returns only a boolean. Its fixed SQL and explicit search path do not expose raw
identity/session tables to service runtimes. It requires an existing active
identity in the same tenant, then applies managed status in the selected country.
The current view contains managed rows; absence means the legacy compatibility
default, not proof that an unknown identity is eligible.

Bank onboarding, current payout destination checks, new franchise licences and
vendor queue reads/transitions use current eligibility. Commission close uses the
last status event strictly before the period's exclusive end, matching the
existing licence interval convention. A later rejection stops future shares and
cash dispatch while preserving prior earned accruals. It does not delete owed
cash, reverse an accepted transfer or manufacture a clawback. Unallocated pool
amounts remain explicit liabilities. Booking/food/catalog recipient adapters also
consume the same authority through their production integrations.

Notification production wiring installs this guard on both queue and dispatch.
Dispatch refreshes consent/preferences, and previously queued messages suppress
after rejection or consent revocation. An authority outage sends nothing and
retains a recoverable queue. SECURITY purpose is the explicit exception so
account recovery remains available. Provider calls use a 30-second context,
shorter than the delivery claim lease; providers must honor that context. The
guard holds the shared tenant lock until that bounded call completes, so an
effective rejection cannot race a newly authorized send. Existing notification
delivery semantics remain at-least-once across a lost external acknowledgment;
providers receive the stable delivery identifier.

The restricted-role PostgreSQL/race lifecycle gate covers all five job roles,
primary validation, concurrent revision writes, replay/conflict, status history,
country/tenant isolation, active identity and bank eligibility, and migration
rollback/upgrade. Financial gates additionally use real captured revenue and
period close to prove earned cash survives later rejection, and verify payout
workers never submit for a REGISTERED/REJECTED holder. Vendor queue gates prove
the same status controls actual list/transition routes. The notification gate
observes provider-call counts and PostgreSQL advisory-lock waiting while an
independent rejection races an in-flight send.
