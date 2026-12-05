# Administrative access policy

PRD §3.3 defines eight roles, nine sections and five configurable actions. It
does not specify initial checkmarks. The defaults in `defaults.go` are the
implementation's least-privilege starting policy, rather than additional PRD
requirements. Every role exposes exactly 45 effective permission decisions.

| Role | Initial section access |
| --- | --- |
| Super Admin | All; protected policy/global authority |
| Tenant Admin | All sections in its trusted tenant/country; no global authority |
| Platform Admin | Settings, Foundation Tools, Program Setup, Experience Studio; Integration Hub read/update; Admin Toolkit read |
| Program Admin | Program Setup and Membership Tiering; Partner Hub/Admin Toolkit read |
| Content Admin | Experience Studio; Partner Hub/Communications read |
| Promotion Manager | Communications; Program Setup/Partner Hub/Admin Toolkit read |
| Participant Admin | Partner Hub; Program Setup/Admin Toolkit read |
| Viewer | Admin Toolkit/Foundation Tools read |

Viewer cannot mutate, even if a corrupt row purports to grant a write. Super
Admin remains capable of recovering policy; denying its cells is rejected.
Neither configurable grants nor organizational/reporting job titles confer
`admin.country.global` or `admin.access.manage`. Only a current trusted Super
Admin receives those protected capabilities.

## Scope and compatibility

An existing session's signed roles are an initial input. An explicit role
binding for that subject, tenant and selected country replaces the input. An
empty role array is a persistent revocation tombstone; it is not a request to
restore old session roles. Runtime SQL cannot delete bindings. Admin subjects
can be opaque SSO identifiers and are not assumed to be consumer identity UUIDs.

The former five-role deployment used Super Admin, Country Admin, Content Admin,
Support Admin and Auditor. Unmanaged legacy sessions keep their original
capability ceiling. Country Admin aliases scoped Tenant Admin; Support Admin
retains support only; Auditor retains masked audit/report reads and exports;
legacy Content Admin retains its existing broad content workflow ceiling.
An explicit managed binding opts into the narrower canonical PRD defaults.
No role is inferred from country/reporting memberships.

Global matrix cells apply first, scoped cells second. Matrix revisions use
compare-and-swap and a consistent global-then-local advisory lock. Role bindings
have independent revisions. Receipt/audit rows and trusted authorization
snapshots are append-only to runtime SQL. Replaying the same successful command
returns without a second mutation; reusing its ID with different facts fails.

## Live enforcement

`NewService(pool, clock)` provides `Evaluate`, `Workspace`, `Apply`, and the
`adminops.Authorizer` hook. The admin handler installs this hook when configured
with the live Policy reader. Production also explicitly installs it on its
operations service. `SetAuthorizer(nil)` means deny all, never legacy fallback.
Legacy constructors without any hook retain explicit test compatibility.

Every HTTP authorization refreshes scoped roles and matrix permissions. Every
operation submission, approval, rejection and dispatch obtains a fresh decision;
list filtering uses one request-local decision. Both the requester and approver
must still be authorized at dispatch. Pending commands whose requester has been
revoked can be rejected but cannot execute. Pre-policy pending commands require
a current managed binding or fresh resubmission; old unproven roles do not
silently authorize an approval. An unavailable evaluator fails closed with a
service-unavailable response. Revoked users can still clear their own session.

Governed `SET_PERMISSION` and `SET_ADMIN_ROLES` require two distinct current
Super Admins with independent fresh MFA. A binding cannot target either actor.
The stored snapshot binds trusted requester roles to the exact command, scope
and change identifier. Roles, global flags and capabilities in an operator's
payload never become authority. The `global` matrix field selects the requested
scope; the trusted current-role decision authorizes it.

Actual domain/action checks supplement historical `.manage` capability aliases:
finance/payouts use Integration Hub; partner onboarding uses Partner Hub;
geography/reporting metadata use Foundation Tools; country controls and policy
administration use Settings. CREATE/UPDATE/DELETE/PUBLISH are distinct.
UPSERT requires both create and update. Reporting assignment creates a dated
membership; ending one updates its effective end; reparenting updates a node.
Masked report export requires Admin Toolkit READ because it exports an existing
authorized view without changing business data. New `admin.reporting.read`
separates report reads from Foundation Tools governance reads. Direct CMS/support
routes also enforce the corresponding section/action. Session responses include
effective permissions/revisions for UI affordances; server decisions remain
authoritative.

## Verification

`go test -race ./internal/adminpolicy ./internal/adminops ./internal/adminshell
./internal/governance` covers legacy ceilings, all roles, mappings, unavailable
authorization and authentication/scope integrity. The integration test
`TestPostgresAdminPolicyLiveRevocationScopeAndGovernedMatrix`, enabled by
`ADMIN_POLICY_DATABASE_TEST_URL`, applies real migrations and runs under the
restricted admin runtime role. It covers simultaneous stale-revision writers,
replay/conflicting replay, immutable audit/tombstones, independent MFA, scoped and
global grants, Viewer immutability, pending requester revocation, an approver
revoked between approval and dispatch, and actual cookie-authenticated HTTP
session/CMS/governance/revocation routes. It uses synthetic isolated data only.
