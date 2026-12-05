# Staging vertical slice

`BE-P2-016` provides both a local synthetic contract harness and a distributed
staging release gate. The cloud gate runs against the same independently
deployed services and gateway routing used by production.

## Journey and evidence

`BE-VSLICE-001` executes these contracts through the gateway:

1. `GET /health/ready`
2. `POST /v1/auth/exchange` for the fixed synthetic customer
3. `POST /v1/serviceability/check` for the Chennai synthetic zone
4. `GET /v1/bootstrap`
5. `GET /v1/home`
6. `GET /v1/catalog/items`

The test verifies signed-token issuance, token expiry and tamper denial,
gateway-derived tenant/country headers, response correlation IDs, incoming
trace propagation, feature configuration, location serviceability, and
deterministic catalog projections. The shell and Dart staging smoke clients
perform the same live journey without printing the access token or response
bodies.

## Local synthetic harness

The `cmd/staging-slice` executable is retained only for local contract and
mobile-development testing. It refuses to start unless all of the following
are true:

- `APP_ENV=staging`
- `SYNTHETIC_SLICE_ENABLED=true`
- `SYNTHETIC_SLICE_SIGNING_KEY` contains 32 to 1024 bytes

Terraform creates the signing-key container only in staging, encrypts it with
the environment data key, and injects it only into the staging platform task.
The key value is provisioned outside Terraform state. Production delivery
builds `cmd/platform`, not the synthetic executable.

It is not built or deployed by the protected cloud delivery workflow.

## Distributed delivery and rollback

The staging delivery workflow builds and signs every selected service image and
SBOM, applies checked migrations, updates the service set in a controlled
sequence, and then runs the complete journey against
`VERTICAL_SLICE_SMOKE_ORIGIN`. Login uses the approved staging identity provider
and protected `STAGING_SMOKE_PROVIDER_TOKEN`, or a fresh Firebase ID token
derived from `STAGING_CUSTOMER_FIREBASE_REFRESH_TOKEN` and
`STAGING_FIREBASE_API_KEY`. Synthetic provider tokens are not accepted outside
development. A failed migration, stabilization, readiness
check, or journey restores every service changed by the release. The uploaded
JSON evidence contains the immutable images, prior task definitions, final
smoke result, and per-service rollback outcomes.

For a laptop rehearsal, start the normal local backend and run the mobile
workspace smoke against its loopback gateway:

```sh
dart run tool/staging_smoke.dart --base-url=http://127.0.0.1:8082 \
  --allow-insecure-local=true
```

Cloud apply remains an owner-controlled operation because it creates billable
resources and requires the authorized AWS accounts, ACM certificate, protected
GitHub environment, role ARNs, staging DNS, and externally populated secrets.

## Investor staging setup and acceptance

1. Use the `ap-south-1` staging AWS account and private state backend. Replace
   placeholders in `infra/environments/staging/terraform.tfvars.example` with
   authorized staging inputs. Point the staging API DNS record at the HTTPS
   load balancer, using an ACM certificate for that hostname. The gateway's
   current-session authority must be reachable over private HTTPS. Allow outbound
   access to the required Google, Razorpay, and SES HTTPS endpoints through the
   private allowlisted egress proxy; retain private ECS task metadata access.
2. Use a separate Firebase project. Register the six `.staging` package and
   bundle IDs in that project, configure Android signing SHA-1/SHA-256, and
   enable email/password, phone, Google and Apple as needed. Enable APNs for
   the three staging iOS app IDs. Keep the server service-account files in
   Secrets Manager; the mobile builds receive only their native client configs.
   Put configs under a protected directory as `<role>/staging/google-services.json`
   and `<role>/staging/GoogleService-Info.plist`. Validate them from the mobile
   workspace with `dart run tool/validate_phase2_integrations.dart`
   `--provider-config-root=/absolute/protected/path --staging-project=<project-id>`.
   Then stage Android configs in `android/app/src/staging/` and iOS configs
   in `ios/Runner/Firebase/staging/` for each app. Set `P4U_REQUIRE_FIREBASE=1`
   for staging iOS validation builds. Use the public staging HTTPS origin
   with `APP_ENV=staging`, `APP_COUNTRY=IN`, and the staging build flavor.
3. Provision separate Customer, Vendor, and Rider demo identities. Firebase
   verifies the identity; the platform still assigns app roles and controls
   access. Set `STAGING_API_BASE_URL`, `STAGING_FIREBASE_API_KEY` and the three
   `STAGING_<ROLE>_FIREBASE_REFRESH_TOKEN` secrets in the protected mobile CI
   environment. The smoke verifies readiness and the three roles through the
   HTTPS gateway. It does not send messages or create an order.
4. Configure an SES sender verified in the staging account and region. The
   notification task role sends only from the configured mailbox. Use a
   verified test recipient while SES is in sandbox. Before enabling the sender,
   use **Email templates** in Admin to submit an English order confirmation
   for the India staging tenant. Include `{{order_id}}` and have a second
   administrator approve the draft in **Operations**. Apply Admin migration
   16 followed by Notification 11 before using this workspace. The deployment
   version in `ORDER_NOTIFICATION_TEMPLATE_VERSION` (default `1`) remains the
   fallback until the first approved publication.
   The SES acceptance records `SENT`; verify delivery separately in the test
   inbox. Firebase remains responsible for password recovery email.
5. Use only Razorpay test keys and a separate test webhook signing secret at
   `/v1/payments/webhooks/razorpay`. Run a test checkout and verify the order
   changes state only after the verified provider callback. On Android and
   iOS, check Firebase sign-in, OTP (test numbers first), Customer Google/Apple
   sign-in, push receipt and deep links, and the protected app routes for each
   role. Validate iOS APNs delivery on a provisioned device before sharing the
   investor build. Do not count emulator fixtures as provider acceptance.
