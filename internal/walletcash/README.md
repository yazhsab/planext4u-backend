# Monetary wallet

This package owns a currency liability separately from the existing reward-points wallet. INR and NGN accounts never mix. Deposits do not count as earned franchise revenue. There is no operator credit endpoint or withdrawal endpoint.

## Validated ledger and funding boundary

A customer explicitly authorizes a top-up amount, currency and hosted provider method. A durable intent precedes provider effects. `CreateWithPayerBefore` carries the initialization deadline through the payment command lock, provider call and subsequent retry; an already initialized session may settle after that deadline. Reads never initialize or retry hosted payments.

A credit requires the actual persisted scoped payment receipt, matching customer, order reference, method, amount, currency and original initialization authorization. Callback payloads are hints only. Replays and restart recovery share a stable payment command and one immutable funding entry.

Generic payment refunds cannot refund credited funding. Only a committed, never-credited compensation authorization permits refund to the original instrument. Pending or mismatched funding facts freeze spending immediately. A subsequently verified funding refund posts a funding reversal; if the money was spent, the ledger retains visible debt. Returns offset that debt rather than creating duplicate spendable money.

Internal purchase authorities use `Reserve`, `Commit`, `Release` and `Refund`. Holds do not expire from a timer while an owning purchase outcome is unknown. Refunds bind the exact original scoped debit and source and cannot cumulatively exceed it. Ledger rows and authorized intent money terms are immutable to the runtime role.

`ApplyProviderOutcome` must be mounted in durable verified payment outcome delivery. Credited top-ups leave the ordinary initialization recovery queue; late refunds still require that outcome hook. `Account` and spending methods consult live owner receipt projections and fail closed even if delivery is delayed.

## API

All routes require authenticated CUSTOMER scope, using gateway-injected tenant, country and subject headers:

- `GET /v1/wallet/cash`: separate balance, reserved amount, available amount, funding hold, debt and up to 100 immutable ledger entries.
- `GET /v1/wallet/cash/topups`: latest 50 original intents.
- `POST /v1/wallet/cash/topups`: exact `{amount_minor,currency,payment_method}` plus `Idempotency-Key`.
- `GET /v1/wallet/cash/topups/{topup_id}`: authoritative refresh without a new charge.

Top-up states: AUTHORIZED, PAYMENT_PENDING, CREDITED, EXPIRED, CANCELLED, FAILED, REFUND_PENDING, REFUNDED, REQUIRES_REVIEW.

## Acceptance tests

`CASH_WALLET_DATABASE_TEST_URL=... go test -race -tags=integration -run '^TestPostgresCashWalletFundingLedgerIsolationAndRecovery$' ./internal/walletcash`

Use a disposable test database. Fixtures apply migrations, run as restricted runtime roles and use synthetic HMAC-verified provider receipts. The gate covers funding consent/authority, concurrency/replay, scope isolation, reservation/debit/refund bounds, pending refund holds and reversal debt, lost references/credit commits, initialization-lock expiry, persisted retry deadlines, captured-money retry protection and late-capture compensation. No demo balance is inserted.

Catalog checkout now integrates separate cash, points and provider tender, original unit/parcel return allocations and customer monetary wallet screens. Food and service booking monetary tender remain a separate implementation phase.

## Purchase consent deadlines

`ReserveBefore` stores a scoped immutable deadline in the same transaction as a new monetary reservation. `CommitBefore` checks that exact deadline after taking the account lock. The owner debit trigger also checks both receipt time and database time, so a delayed or mixed-version caller cannot create a first debit after consent. A committed receipt can still be acknowledged after expiry; it is not charged again or erased. Reservations are never released solely by a timer: the owning purchase must durably cancel its effects and release/refund them.

Existing accepted legacy cash intents retain their original API behavior. Fresh catalog cash authorization uses the paired deadline capability and requires wallet000007; absent capability/schema is an unavailable dependency, not a claim that customer funds failed reconciliation. Core cash account/top-up Ready has no new dependency until purchase deadline authority is used.

`TestPostgresCashPurchaseConsentSurvivesLockWaitAndLostAcknowledgement` uses `CASH_PURCHASE_CONSENT_DATABASE_TEST_URL`; the actual catalog counterpart `TestPostgresCatalogCashFirstDebitCannotCrossHeldConsentDeadline` uses `CHECKOUT_CASH_CONSENT_DATABASE_TEST_URL`. They block on real PostgreSQL account locks across consent expiry, verify no late first debit, retain unknown reserves until owning-source cancellation, enforce deadline immutability and replay actual committed money after restart.
