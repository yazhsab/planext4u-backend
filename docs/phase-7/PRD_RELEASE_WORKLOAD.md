# Local PRD release workload

Run this gate from the backend repository with the local PostgreSQL
`AUTHORITY_DATABASE_TEST_URL` configured, Go on PATH, and a PostgreSQL client.
The runner uses the configured maintenance connection to create one fresh
database per case. Each case applies the repository migrations, uses synthetic
fixtures and service roles, and removes its generated database when it exits.

```sh
python3 scripts/verify-release-workload.py
python3 scripts/verify-release-workload.py --case dispatch --report /tmp/p4u-dispatch-smoke.json
```

The smoke gate measures elapsed wall time and nearest-rank p95 by operation.
Each measured stage has a 15-second deadline. The default HTTP stages use the
owning service's production handler on loopback with synthetic trusted scope
headers. Opt-in classifieds, checkout, advertising, and dispatch cases
measure authenticated Gateway routes.

| Case | Work and correctness checks | Local latency budget |
| --- | --- | --- |
| Classified filtering | 96 concurrent HTTP reads across eight workers. Both cursor pages must return the exact registered neighborhood matches from 60 fixture listings. The nearby listings use identical locality text. Public results exclude private contact and owner data. | 300 ms p95 for search reads. |
| Q-commerce dispatch | Eight purchased synthetic COD orders reach READY through the ordering role. Four workers seed eight distinct governed delivery tasks. One bounded offer batch feeds the 48 HTTP reads checking the exact order and warehouse visible to each dedicated rider. The job, authorization and task counts must agree after a replay. | 250 ms p95 as a local target for rider offer reads. Worker and batch latency are reported. |
| Ad telemetry | 48 placement admissions and 48 distinct diagnostic posts across eight workers. Eight concurrent posts of the final admitted impression create one event and seven replays. A fresh impression at the cap is denied. Stored diagnostics must equal consumed budget, and the synthetic provider's report call count must be zero. | 400 ms p95 for each HTTP stage. |

## Linux guest on the laptop

Use the Linux guest mode to measure the handlers, PostgreSQL, and Redis
inside the same Linux network namespace. This removes the host port forwards
from the measured path. Provide a local Docker context with the cached
`postgres:17.10-alpine3.22` and `redis:8.10.0-alpine3.23` images. The runner
cross-compiles the integration test executables using the repository's Go
toolchain. It starts its own PostgreSQL container and creates a fresh database
for each case. Each authenticated case gets a fresh Redis container. The
namespace exposes no host ports and has no external network.

```sh
python3 scripts/verify-release-workload.py --linux-docker-context colima-p4u-validation \
  --case checkout-edge --case dispatch-edge --case advertising-telemetry-edge \
  --report /tmp/p4u-linux-edge-smoke.json
```

Both execution modes use the same fixtures, correctness checks, and latency
budgets. The JSON report identifies the execution mode and race detector
setting. Guest mode uses static Linux executables without race instrumentation.
Use host mode for race validation. A passing report requires cleanup of the
disposable databases and containers.

## Authenticated classifieds through the Gateway

```sh
python3 scripts/verify-release-workload.py --case classifieds-edge \
  --report /tmp/p4u-classifieds-edge-smoke.json
python3 scripts/verify-release-workload.py --profile sustained --case classifieds-edge \
  --baseline-rps 20 --baseline-seconds 30 --burst-seconds 10 \
  --soak-seconds 60 --workers 16 --report /tmp/p4u-classifieds-edge-sustained.json
```

This case runs the same neighborhood and cursor checks through the production
Gateway handler, a signed Identity authority over loopback TLS, and the Local
Vertical owner using their restricted PostgreSQL roles. It needs Docker and
the cached `redis:8.10.0-alpine3.23` image for a separate password-protected
loopback limiter. Use `--redis-docker-context` to select a local Docker context
when needed. The runner removes its temporary Redis container and database.

Every measured response must have one fresh signed Identity check and one
correctly scoped owner request. Additional checks outside the latency sample
cover missing and invalid credentials, injected trust headers, a validly signed
token for the wrong country, session revocation, and Redis principal isolation.
The test temporarily revokes an Identity table read grant inside its generated
database. Both Gateway readiness and a signed request must fail closed until
the grant is restored, after which both exact result pages must return.
The p95 budget is 300 ms and the sustained phases and drains must fit inside a
14-minute signed-session window.

## Authenticated checkout quotes through the Gateway

```sh
python3 scripts/verify-release-workload.py --case checkout-edge \
  --report /tmp/p4u-checkout-edge-smoke.json
python3 scripts/verify-release-workload.py --profile sustained --case checkout-edge \
  --baseline-rps 20 --baseline-seconds 30 --burst-seconds 10 \
  --soak-seconds 15 --workers 16 --report /tmp/p4u-checkout-edge-sustained.json
```

This case shares the same signed Identity and disposable Redis fixture. It
posts fresh idempotent quote commands through the real Checkout handler and
restricted PostgreSQL Commerce and Wallet roles. The cart uses a
synthetic catalog snapshot and the pricing policies come from the synthetic
checkout fixture. Each accepted quote must match the exact expected totals
and its durable quote and replay rows. A separate eight-way retry must
produce one quote. Changed payloads and another signed customer's access to
the address are denied.

The Identity fault must leave a fresh quote key unused. Restoring the Identity
grant must allow that key to create one exact quote and replay it unchanged.
The fixture also verifies zero payment-provider calls, orders, stock
reservations, and wallet debits. The p95 budget is 350 ms and sustained phases
and drains are bounded to eight minutes for the ten-minute quote fixture.

## Authenticated advertising placement through the Gateway

```sh
python3 scripts/verify-release-workload.py --case advertising-edge \
  --report /tmp/p4u-advertising-edge-smoke.json
python3 scripts/verify-release-workload.py --profile sustained --case advertising-edge \
  --baseline-rps 20 --baseline-seconds 30 --burst-seconds 10 \
  --soak-seconds 15 --workers 16 --report /tmp/p4u-advertising-edge-sustained.json
```

This case sends customer placement requests through the Gateway, signed
Identity authority, Redis limits, and the restricted Advertising runtime.
It checks exact Android and iOS policy revisions, rejects disabled and
expired-proof placements, and excludes matching policies in other tenants and
countries. Advertising consent gates serving configuration. Analytics consent
separately gates unique diagnostic admissions bound to the customer and
session. Forged scope and revoked sessions are denied, and the exact placement
and admission resume after an Identity database fault.

The gate measures placement selection with synthetic verification proofs.
It makes no network ad requests and exercises no provider auction or creative
ranking. No diagnostic events, report imports, or cash receipts are created.
The p95 budget is 400 ms. Sustained phases and drains must fit within 14
minutes and the profile can offer at most 9,950 operations.

## Authenticated advertising telemetry through the Gateway

```sh
python3 scripts/verify-release-workload.py --case advertising-telemetry-edge \
  --report /tmp/p4u-advertising-telemetry-edge-smoke.json
python3 scripts/verify-release-workload.py --profile sustained --case advertising-telemetry-edge \
  --baseline-rps 20 --baseline-seconds 30 --burst-seconds 10 --soak-seconds 60 \
  --report /tmp/p4u-advertising-telemetry-edge-sustained.json
```

Each operation obtains a signed placement admission and records an impression.
Every fifth operation includes a click, and every tenth impression is replayed.
The workload checks current Identity authority on each request, denies
cross-customer use of an admission, and retries a write after restoring a
disposable Identity database grant. Eight concurrent copies of the final
impression create exactly one row. The fixture verifies that the resulting
budget is full before it checks that a fresh write is rate-limited and the
accepted impression still replays.

The test holds one placement's daily budget lock until another placement in
the same tenant and country records an impression. It reconciles impression
and click counts and consumed budgets in PostgreSQL. Expected provider report
calls and financial rows are both zero. This workload uses synthetic
verification proofs and SDK diagnostics.

The p95 budget is 400 ms per measured operation. Sustained profiles accept at
most 4,000 arrivals, and phases and drains must fit within 14 minutes and one
UTC budget day. Use `--redis-docker-context` when the local Docker stack runs
under a named context.

## Authenticated Rider dispatch through the Gateway

```sh
python3 scripts/verify-release-workload.py --case dispatch-edge \
  --report /tmp/p4u-dispatch-edge-smoke.json
python3 scripts/verify-release-workload.py --profile sustained --case dispatch-edge \
  --baseline-rps 20 --baseline-seconds 30 --burst-seconds 10 \
  --soak-seconds 15 --workers 16 --report /tmp/p4u-dispatch-edge-sustained.json
```

This case measures exact current duty and scoped offer reads through the
Gateway, signed Rider sessions, Redis limits, and the restricted Fulfillment
owner. It publishes two synthetic offers in different zones through the owner
API. The rider receives an empty offer queue off duty and the exact local
offer when active. Another signed Rider account cannot read that duty.

Setup exercises the exact-duty HTTP commands outside the latency sample.
An ended duty cannot accept a new location or end a later duty, even at the
same revision. Exact prior replies replay without making old coordinates
operational. An Identity database fault blocks a fresh location request.
After recovery that same key writes once and the measured reads preserve the
duty, location, attendance, offer, and replay state.

The p95 budget is 250 ms and phases and drains must fit inside a 14-minute
signed-session window. The separate direct dispatch case covers Q-commerce
orders, warehouse routing, assignment, and outbox synchronization.

## Sustained local workloads

```sh
python3 scripts/verify-release-workload.py --profile sustained \
  --baseline-rps 20 --baseline-seconds 30 --burst-seconds 10 \
  --soak-seconds 60 --workers 16 --report /tmp/p4u-classifieds-sustained.json

python3 scripts/verify-release-workload.py --profile sustained --case advertising \
  --baseline-rps 20 --baseline-seconds 30 --burst-seconds 10 \
  --soak-seconds 60 --workers 16 --report /tmp/p4u-advertising-sustained.json

python3 scripts/verify-release-workload.py --profile sustained --case dispatch \
  --soak-seconds 8 --report /tmp/p4u-dispatch-sustained.json
```

The default sustained case is the direct classifieds owner path. Both
classifieds cases check the two cursor pages for the exact registered
neighborhood and absence of private data.

Advertising schedules impressions. Each operation gets a fresh signed admission
and immediately posts an unverified SDK diagnostic. Every tenth accepted
impression is retried during load. After the phases, eight concurrent posts of
one new admission must fill the final budget slot exactly once. At the cap, a
fresh admission must receive HTTP 429 and an accepted admission must still
replay. Stored impressions and consumed budget must match, with zero provider
report calls and zero report imports. This case requires enough time before
UTC midnight to check one exact daily budget. The synthetic request limiter
allows the workload to exercise the service's daily budget independently.

Dispatch prepares unique physical-stock COD purchases in `PACKING`. Each arrival
starts a dedicated rider, records a fresh location, advances one purchase to
`READY_FOR_HANDOVER`, runs the ready and offer workers, checks the rider's scoped
HTTP offer, and accepts it through the fulfillment service. The assignment
replays and synchronizes back to ordering. Job, authorization, assignment, and
completed outbox counts must agree. This case uses a single worker and caps the
fixture at 40 distinct orders. Its defaults are a 2-second warm-up and an
8-second baseline at one assignment per second, then a 4-second burst at 2.5
assignments per second. Dispatch reports full workflow latency. The separate
smoke profile gates HTTP offer reads against their endpoint budget.

The classified and advertising profiles default to a 3-second warm-up, a 30-second baseline at 20
operations per second, and a 10-second burst at 50 operations per second. The burst
always uses 2.5 times the configured baseline. The optional soak repeats the
baseline rate for up to 900 seconds. The command's help lists all local bounds.
Each phase reports planned arrivals, successful operations per second, correctness
or HTTP failures, concurrency drops, scheduler misses, p95, and p99. It measures
latency from the scheduled arrival through the verified response. The advertising
latency includes both admission and diagnostic requests and any scheduled retry.
Failed or missed operations fail the phase, as does p95 above 300 ms for classified
search or 400 ms for the advertising sequence after warm-up. The runner returns
success only after the generated database is removed.

## Production capacity acceptance

The local profile reuses the repository's [capacity and SLO model](../phase-1/CAPACITY_SLO_MODEL.md).
Production acceptance requires calibrated request mixes and data sizes on a
production-equivalent deployment, a 30-minute peak baseline, a 10-minute
2.5× burst, and an 8–24-hour soak. It also requires dependency degradation,
event replay and failover checks. Real payment, map, push, and ad-provider
sandboxes have separate acceptance requirements. The local diagnostic data
represents unverified SDK events.
