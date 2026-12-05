# Verified vendor and rider settlements

The production PostgreSQL service never accepts an operator `success` flag as bank evidence. `POST /v1/payouts/{id}/execute` is retired with HTTP 410. Direct operator approval and raw gross/kind settlement seeding are denied when the verified settlement engine is installed. The in-memory compatibility fixture is not a payment authority.

## Credit and destination authority

Catalog credits bind the original accepted checkout intent, purchased vendor lines and commercial policy, completed order and actual captured payment/points/cash tender. Food and booking authorizations freeze their explicitly governed supplier policy before customer financial effects; the credit factory derives the original supplier amount. Booking advances cannot fund the full supplier liability until the authorized final balance is captured. Historical sources without original supplier proof remain in review. A legitimately zero net supplier agreement creates no cash credit.

Rider terms are frozen at acceptance and compared to the delivered assignment and governed original dispatch tariff/source. Manual legacy task amounts do not become verified merely by copying them into a ledger. A customer refund does not erase already delivered rider labor.

`SeedSupplierSettlement` accepts source kind, source ID and scoped account only, never a caller amount or replacement rate. `RunSettlementAccrualOnce` durably scans completed catalog/food/booking sources. The seek cursor wraps after every pass; durable review/retry/zero-payable records prevent one bad source from starving later work. Credits and their source metadata are immutable to runtime roles. Missing source authority or a database outage cannot fund a payout.

The destination comes from the authenticated hosted bank-verification record for the same tenant, country, holder and VENDOR/RIDER application. It must still match the approved vendor/rider onboarding bank reference and normalized holder name. Current identity and participant eligibility are checked. Neither mobile nor administrative requests accept raw bank details or beneficiary tokens. A fresh provider proof must echo the exact persisted destination binding.

## Cash protocol and recovery

Source-backed credits are reserved atomically and cannot be concurrently spent. Independent governed request/approval actors cannot be the beneficiary. Commands use exact revision checks, immutable replay fingerprints and trusted server authorization; the public API cannot supply governance roles.

The complete transfer intent and stable payout UUID exist before any external effect. The worker records a dispatch marker, performs authenticated lookup first and only submits after a correlated `NOT_FOUND`. Submission uses the same `settlement-payout:<UUID>` idempotency key on every recovery. The final preflight holds shared participant/source authority locks across the bounded provider submission; lifecycle changes and source reversals serialize with that boundary. It does not hold the payout account lock while waiting for the provider, so another process can recover an expired lease by status lookup.

Responses require HMAC authentication over an unpredictable request nonce, method, path, HTTP status and exact response bytes. Amount, currency, holder, application role, original bank verification, destination and payout ID must all match. Strict JSON parsing rejects extra fields and oversized replies. A signed `PENDING` response is not paid cash. A transport failure or ambiguous acknowledgement keeps the reservation until authoritative recovery. Transfer, receipt and final bank settlement references are checked under common locks across both franchise and vendor/rider payout engines, including older settlement references.

The provider bridge must guarantee stable idempotency, strongly authoritative lookup and monotonic receipt sequences. `FAILED` is a definitive terminal no-transfer outcome; only this outcome may release an unpaid reservation. A later contradiction is retained as an immutable anomaly. Once a matching success proves cash paid, later failure/refund/revocation cannot erase it. Source shortfalls, contradictory receipts and late cash are reconciliation obligations; the code never implies that cash has been clawed back.

## Deployment and validation

The paired rollout requires bankverification 3, supply 4, fulfillment 19 and 21, the independently released payment/wallet/catalog/food/booking source-reader and supplier-policy migrations, and fulfillment 20 for governed rider origin projections. `PayoutReady` verifies actual SELECT privileges on every narrow source projection for the configured runtime role. Apply the full owner-scoped migration set before enabling new constructors. Missing provider configuration leaves requests and transfer work disabled; accruing independently proven supplier debt does not require a bank provider.

Configure the protected provider-neutral bridge through `SETTLEMENT_PAYOUT_PROVIDER_URL`, `SETTLEMENT_PAYOUT_TOKEN_FILE`, and `SETTLEMENT_PAYOUT_HMAC_KEY_FILE`. Optional settings are `SETTLEMENT_PAYOUT_TIMEOUT` and `SETTLEMENT_PAYOUT_POLL_INTERVAL`. The bridge must recognize the opaque beneficiary aliases issued by the [hosted bank verification bridge](HOSTED_BANK_ONBOARDING.md) for the exact original account and application role.

The actual PostgreSQL gate is `SETTLEMENT_PAYOUT_DATABASE_TEST_URL` with `TestPostgresVerifiedSettlementPayoutRecoverySourceRefundReplayAndBankScope` in `internal/checkout` (`-race -tags=integration`). It uses restricted fulfillment/admin roles, a real completed purchased source with captured mixed tender, and authenticated local HTTP provider receipts. It covers concurrent reservations, scoped bank authority, independent approval/replay/revisions, immutable financial facts, lost acknowledgements, process restart, expired leases, final contradictions, pre/post-transfer refunds, bounded lifecycle serialization, durable accrual recovery, and both-direction cross-engine transfer/receipt/settlement-reference reuse. Independent FOOD/BOOKING source gates use the same production credit producer. Mobile `verified_settlement_test.dart` verifies server-owned eligibility, claims, role binding and bank-confirmed paid display.

The `BANK_VERIFICATION` authority gate also exercises the hosted-to-settlement
handoff for vendor and rider sessions through restricted PostgreSQL roles and a
read-only signed destination proof. Both gates use synthetic local credentials
and fixtures.
