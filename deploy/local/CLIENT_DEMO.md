# Client demonstration on this Mac

Updated on 5 November 2026. This runs the repository's services and native apps
against a local PostgreSQL database. Authentication, payments and bank providers
are synthetic. Demo actor approvals and the admin statistics are fixtures, not
evidence of real KYC, revenue or production readiness.

## Start the backend

From `/Users/gauyazhsab/planext4u/planext4u-backend`:

```sh
colima start --profile p4u-validation --cpu 4 --memory 6
python3 scripts/local-demo.py start
python3 scripts/local-demo.py status
```

The current installation is the reviewed216-migration backend with all13 services
ready and a compatible accepted905-test mobile baseline. A newer customer-only
language/UX candidate is undergoing emulator validation; its partial native
builds are diagnostic. Use `start` to resume the existing
installation. Its private saved environments retain the exact reviewed identity,
transaction and admin settings and verify each binary hash before restarting.
`prepare` is reserved for a fresh installation; it now refuses an existing paired
installation because the initial fixtures and concurrent source must not replace
accepted local records. Do not rerun actor fixture SQL over this installation.

Later updates require an immutable source snapshot, full backend and paired mobile
validation, a private restore-tested backup, additive migrations only, and a paired
service replacement. The213 upgrade adds five financial/activity migrations to the accepted208 cohort.
All13 services are ready after a forward correction to the gateway route prefix
`/v1/advertising` (no trailing slash). The source is
`/private/tmp/p4u-export-retirement216-source-bd_4t1et`.
Live gateway authority uses a protected purpose-specific identity/gateway HMAC key;
owned payment recovery uses a separate protected32-byte cursor key. Saved runtime
environments retain both paths and the prospective activity flag. The retained
return worker remains off until configured; no costs or approvals were seeded.
The subsequent Homes privacy update replaces only transaction, with its exact
saved environment and a private binary rollback retained. It adds no migrations
or mobile API changes; current213 backup/restore and seven affected actual
PostgreSQL gates passed. See `continuation/home-owner-privacy213` evidence.
The new reward keyrings and dedicated wallet login remain under the private local
state directory. Reward policies default off; no award amounts or approvals were
seeded. Never include these credentials, database dumps or saved environments in
client artifacts.

Docker context is `colima-p4u-validation`; dependencies and service ports bind to
loopback. Docker Compose, Go, PostgreSQL client tools and Xcode are required.
`start` resumes the existing Compose containers and checks their health before
starting the backend. It starts the Gateway after its dependencies. Both
`start` and `status` return a failing exit code if readiness fails. Compose
applies the configured log rotation when creating a container.

The gateway is `http://127.0.0.1:8082`. Service logs, PID files and generated local
secrets are under `.local/client-demo`. This directory is ignored by Git; do not
include it in a client package. `python3 scripts/local-demo.py stop` stops only
the service processes started by this script. Docker dependencies remain running.

The214 promotion release adds only commerce13 and replaces transaction/admin.
All115 actual PostgreSQL/race gates, backend verification,278 admin tests,35 browser
checks and845 mobile tests/six native builds pass. One desktop-only browser case
is intentionally skipped on mobile. All3 iOS apps and their Flutter kernels match
validated artifacts. Campaign publication defaults off; no campaign or approval
has been seeded. Current evidence is `continuation/promotions214`.

## Current generated-export retirement216 update

The current update replaces identity only, preserving its exact environment,
all12 other processes/binaries, all432 SQL files and ledger timestamps. Full
verification passed. The120 selected authority cases are109 dependency-identical
inherited results plus11 fresh affected results; all133 referenced runner
databases were removed. The216 private snapshot/restore matched34 counts and
1647 runtime ACLs. Independent post-rollout checks verify13 READY services,
all20 routes, privacy flags and the original complete120-section export.

Generated encrypted pages/ZIPs retire at expiry or global account unavailability,
with retryable cleanup and late-writer tombstones. Original source records,
financial history and user-saved ZIP copies remain governed separately.
No statutory retention duration is inferred. Current evidence is
`continuation/export-retirement216`.

## Previous notification privacy216 update

The current backend source is `/private/tmp/p4u-privacy216-v2-source-vimtk5i7`.
Identity18 is additive; all215 old migration records/timestamps remain unchanged.
Only notification and gateway were replaced;11 other processes and the accepted
905-test mobile apps are unchanged. All33 mobile contract inputs match exactly.
Full final backend verification passed, with119 accepted actual authority case
results:116 source/dependency-identical inherited plus3 fresh affected cases.
All122 diagnostic/final disposable databases were removed. Evidence explicitly
does not describe this as a single fresh119-case final run.

Saved runtime environments enable `NOTIFICATION_CONTACTABILITY_ENABLED=true`
and `ACCOUNT_EXPORT_ROUTES_REQUIRED=true`. Current notification admission blocks
disabled/effectively deleted identities for every purpose, including SECURITY.
FCM rechecks devices after OAuth and fails closed on unregister/scope changes;
transient lookup/key failures remain retryable. Historical money predicates and
financial records are unchanged. There was no actual provider send or erasure.
The restore-tested215 backup covers34 counts and1646 runtime ACLs. Current
independent checks verify13 processes,20 routes, the live function and15 installed
app files. See `continuation/privacy216`.

## Current account-export release

Release215 adds identity17 and replaces gateway, identity, transaction, catalog,
media, notification, support and admin. Full verification and one fresh complete
118/118 actual PostgreSQL/race run passed without skips. All214 prior migration
pairs and ledger timestamps remain unchanged. The mobile905-test source passes
all six native builds and all15 actual installed native/Flutter file hashes.
The admin UI remains its separately accepted278-test/35-browser overlay.

Seven exact `/v1/export-sources/<owner>` prefixes must map to their owning
services: identity8083, transaction8086, catalog8085, media8087,
notification8089, support8092 and administration8090. The final gateway route map
preserves all13 old mappings and adds those seven (20 total). Omitting these
routes leaves the ordinary app functional but prevents export collection. The
initial omission and its same-binary gateway correction are recorded separately.
Saved validated runtime metadata includes the corrected map for restart.

Dedicated export keys/cursors and the0700 artifact directory are private local
state. Local technical expiry is24h with one unexpired job per owner; this does
not set legal retention. The ZIP describes selected-country and shared account
records, field exclusions and membership. It excludes media bytes, credentials
and internal recovery cursors. Values are collected over time.

One synthetic customer export completed120/120 sections and a40,985-byte ZIP
saved through the simulator's On My iPhone folder picker. Vendor/rider export
lists remain separate and empty, and rider remains off duty with location off.
No new financial or external-provider action occurred. The saved ZIP stays in
that simulated device; it is not part of the client documentation package.
Current evidence is `continuation/account-export215`. The earlier walkthrough
PDF/DOCX and40 screenshots remain historical, unchanged artifacts.

## Start the admin portal

Run the following command from the backend repository with Node 22.12 or newer
on your PATH.

```sh
ADMIN_API_ORIGIN=http://127.0.0.1:8090 node \
admin-web/node_modules/vite/bin/vite.js \
--host 127.0.0.1 --config admin-web/vite.config.ts admin-web
```

Open `http://127.0.0.1:4173`. Configure the admin runtime to enable browser
sign-in using the [administrator OIDC settings](../../docs/phase-2/SECURE_ADMINISTRATOR_SHELL.md#browser-sign-in).
Development permits a loopback OIDC issuer and callback for local acceptance.
The signed identity exchange remains available to the trusted identity broker.
The production admin still requires HTTPS and MFA. Local loopback HTTP is
enabled only in development.

## Run the native mobile apps

Use Flutter 3.41.4 and the booted iOS simulator
`7AAB1DDB-49B6-4FEC-9DE1-491014F19998` named Planext4u Validation. From the reviewed mobile snapshot
`/private/tmp/p4u-mobile-source-215-account-export-v2-li0rldgg`, run each app in its own
terminal by changing `customer` to `vendor` or `rider`. The canonical tree contains
new privacy, recovery and financial work and must receive its own validation before installation:

```sh
cd apps/customer
/private/tmp/planext4u-flutter-3.41.4/bin/flutter run \
-d 7AAB1DDB-49B6-4FEC-9DE1-491014F19998 \
--flavor development --dart-define=APP_ENV=development \
--dart-define=API_BASE_URL=http://127.0.0.1:8082
```

All three development apps are already installed on that simulator. Use
“Continue with local development account”; the local fake provider maps each
app to its synthetic customer, vendor or rider identity. Do not enter real
personal data. Customer serviceability is configured for Chennai postal codes
600001, 600002 and 600003. For checkout, use the synthetic Demo Home address
already saved on the demonstration customer and choose cash on delivery.

## Demonstration limits

The captured customer order is persisted, quoted by the backend and accepted
through the vendor app. Cash has not been collected. Rider onboarding and duty
screens run, and permission denial prevents duty from starting. GPS tracking,
delivery completion and evidence upload were not demonstrated in this session.
Live Firebase, payment, bank, push and RTC/TURN providers are not configured.
The OpenTelemetry collector is not running; local logs contain exporter warnings.
The current PRD continuation tracker identifies remaining business modules. The
earlier walkthrough and screenshots are historical artifacts and remain unchanged.
Do not interpret healthy services or passing source tests as full PRD acceptance.

### Refresh expired delivery windows for local checkout

Run `python3 scripts/local-demo.py refresh-delivery-slots` from the backend
checkout. The command adds upcoming Chennai demo windows in India time. It
uses the loopback demo database and leaves existing windows, consumed
capacity, checkout quotes and orders intact. Repeating the command on the
same day skips already provisioned windows.
