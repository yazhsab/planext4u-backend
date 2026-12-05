# Investor staging on the VPS

The public API is `https://staging-api.planext4u.com`. The isolated runtime is
`/opt/planext4u-investor-runtime`, running as `planext4u-staging` with
`APP_ENV=staging`. The earlier private fixture preview is a separate installation
and is not the public API upstream.

## Operations

Application units use `planext4u-investor-stage@<service>`. There are thirteen
application services, plus the private media worker. Check `/readyz` and each
unit's journal before restarting only the affected service.

The runtime uses TLS PostgreSQL on loopback 35432, authenticated TLS Redis on
36379, and TLS/JWT NATS on 34222. The active database is
`p4u_investor_staging_v2`, with 372 migrations and restricted service logins.
The original empty staging database was retained when the Firebase demo actors
were provisioned; identity immutability triggers were preserved.

Internal HTTPS proxies listen only on loopback 48080 and 48082–48095. Their
private CA is combined with system roots for backend clients. Internal leaf
certificates expire after 90 days and require rotation before expiry. Public
HTTPS uses the existing Let's Encrypt renewal timer.

Private S3 traffic uses `/p4u-investor-staging/` on the public HTTPS host, with
the signed path preserved. There is no anonymous bucket policy. Versioning is
enabled. ClamAV scans original and processed objects; processing fails closed
when scanning fails. The Python worker is behind the internal HTTPS proxy and
requires separate scanner and processor tokens. Install its dependencies from
`requirements-media-worker.txt` in the dedicated runtime virtual environment.
The normal media service performs sealed visual processing with FFmpeg and its
image decoder. Specialized evidence retention configurations still require
their own admission and provider validation; ordinary upload success does not
establish that qualification.

Secrets belong in the runtime's protected directories and secret files. Do not
copy them into this repository, download bundles, command arguments or logs.
The live Razorpay key is enabled through the explicit
`RAZORPAY_ALLOW_LIVE_STAGING=true` operator setting; alternate API origins remain
forbidden. The independently generated webhook secret is in
`runtime/secrets/razorpay-webhook`. Register it in the merchant dashboard for
`https://staging-api.planext4u.com/v1/payments/webhooks/razorpay` before claiming
webhook delivery is qualified. A completed live checkout charges real money.

The gateway must allow **POST only** at that exact webhook path through
`ANONYMOUS_ROUTES`. Authentication there is Razorpay's HMAC, rather than an app
login. Staging verifies that an invalid signature is rejected and a valid
signature reaches event validation. That preflight does not represent delivery
from the merchant dashboard or a captured payment.

The transaction worker runs task creation, customer-code notification, governed
offer publication and rider-offer notification. Publication requires a dedicated
rider with an active duty and fresh location. Expired unclaimed offers can be
published again under their original server-owned authorization; assigned or
picked-up work is never automatically taken from its rider by that recovery.
The synthetic hub fixture has a seven-day geography/facility validity window;
renew that test authority explicitly before further investor testing after expiry.

## Investor data and access

Dedicated Firebase Customer, Vendor and Rider accounts are linked to synthetic
demonstration profiles. Access details are stored privately on the build laptop
and excluded from public downloads. New Firebase accounts receive only their
backend-authorized roles; client or Firebase role claims do not grant access.
Development fixture authentication is rejected by the public runtime.

The demo area is Chennai, PIN 600001. Products, the service offering, restaurant
and preapproved Vendor/Rider profiles are synthetic. Approval is not evidence of
real KYC, bank verification, past sales or payouts. Demo availability refreshes
create future slots without changing existing bookings or accepted orders.

## Validation and external gates

Android integration checks cover native Firebase email/password authentication,
public HTTPS exchange, bootstrap, role workspaces and real foreground FCM receipt
for all three apps. Separate tests launch each normal app entrypoint, submit its
sign-in form and verify that its authenticated application renders. The signed
release APKs use the normal entrypoints; these integration tests run debug builds.
Storage checks cover signed uploads, sealed image processing, ClamAV rejection
of the standard antivirus test sample, unsigned-read denial and test cleanup.

These checks do not qualify every product journey. Real OTP SMS needs Firebase
Blaze billing, which was verified active on 2026-11-14 along with enabled Phone
and Google providers. Actual SMS receipt and interactive Google sign-in still
need device/account qualification.
Transactional email needs a configured provider and verified sender. Real bank,
KYC and payout flows need their external provider activation. The merchant
dashboard webhook registration and real payment lifecycle remain unqualified.
iOS is deferred. No live charge, refund or transfer is part of these checks.

`providers.env.example` documents the required external settings. The Firebase
service account is not an SES credential, a hosted bank-verification credential
or a Razorpay dashboard login. Blaze activation does not establish actual SMS
receipt. Merchant dashboard access is required to register its webhook.
Email and hosted bank activation require their own provider credentials.

## Transactional email with Resend

The notification service supports `EMAIL_PROVIDER=resend` with
`RESEND_FROM_EMAIL` and an absolute `RESEND_API_KEY_FILE`. Keep the key in
`runtime/secrets/resend-api-key`, readable only by the service account and
administrators. A sending-access key is sufficient; it does not need domain
management permissions. Confirm the sender domain in the owner's Resend account
before enabling delivery. A restricted key cannot list or verify domains.

On 2026-11-14 the Resend adapter was installed in the staging notification
service and its key was provisioned in the protected server directory. Provider
API qualification passed using Resend's simulated-delivery address, including
an identical replay returning the same message ID. Normal transactional sending
remains disabled until the owner confirms a verified From address. This test
does not attest to delivery to an investor's or customer's inbox.

Resend and SES share current Firebase verified-email resolution and the final
contactability check. The current paired Admin and Notification build requires
Admin migration 16, Notification migration 11, Configuration migration 36
and Identity migration 27. Stop older workers before migration. Apply Admin 16
before Notification 11 and Configuration 36 before Identity 27. Follow the
[dispatch recovery runbook](../../docs/phase-2/NOTIFICATION_FOUNDATION.md#verified-order-email-and-dispatch-recovery). Neither provider accepts a recipient address from message
data. Both require Firebase Auth credentials, the same project as push, and
`NOTIFICATION_CONTACTABILITY_ENABLED=true`. Firebase authentication emails remain
separate from this transactional notification provider.

Resend sends only to its fixed HTTPS API, refuses redirects, and uses a stable
delivery-specific idempotency key. Explicit rate-limit rejections can be retried.
Lost responses, server failures and concurrent/conflicting idempotency results
are not blindly retried: Resend's deduplication window is only 24 hours. Provider
acceptance is recorded as `SENT`, never as proof of mailbox delivery. Provider
error bodies, API keys and resolved recipient addresses must not enter logs.

The signed Resend receipt endpoint uses an independent webhook secret.
Set the private `RESEND_WEBHOOK_SECRET_FILE` and register the exact
`/v1/provider/notification-receipts/resend` POST in Resend and Gateway.
Follow the [receipt runbook](../../docs/phase-2/NOTIFICATION_FOUNDATION.md#signed-resend-delivery-receipts).
The provider account signs the callbacks. Email dispatch uses its separate
sending key. The paired release includes the
[order email review](../../docs/phase-2/NOTIFICATION_FOUNDATION.md#admin-order-email-review).
Set the fallback version with `ORDER_NOTIFICATION_TEMPLATE_VERSION` and use
the [template approval workflow](../../docs/phase-2/NOTIFICATION_FOUNDATION.md#approved-order-confirmation-templates)
for governed updates.

To retain SES, use `EMAIL_PROVIDER=ses` (or the existing SES settings without a
selector), configure its verified sender/region and AWS credentials, and remove
Resend settings. Mixed configurations fail at startup. Both provider options
use the same database migrations and Android builds.

The additional Android phone qualification uses three reserved fictional
Firebase phone numbers attached to the dedicated demo accounts. It sends no
SMS. The US region needed for those reserved fixtures is enabled only during
the automated check, then the original India-only region policy is restored.
App-verification test settings exist only in the excluded integration-test
entrypoint. Release APKs retain normal Firebase app verification.

## Segmented push activation

Apply Configuration 37, Admin 17 and Notification 12 in that order before
replacing the paired Admin and Notification services. Keep
`SEGMENTED_PUSH_ENABLED` off until Firebase push and the applicable Marketing
policy are qualified for the environment. Then use the
[broadcast workflow](../../docs/phase-2/NOTIFICATION_FOUNDATION.md#segmented-push-broadcasts)
with a dedicated test audience to verify scoped delivery.
