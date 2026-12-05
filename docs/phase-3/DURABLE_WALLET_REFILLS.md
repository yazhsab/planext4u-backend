# Durable wallet refill recovery

Commerce9 saves a scoped immutable wallet-refill authorization before payment initialization. It binds the caller key, exact offer price/currency, method, points, bonus and points lifetime. Payment commands use fixed bounded keys. Restart recovery reads actual scoped payment records and preserves the purchased terms even if today's offer is removed or changed. An expired authorization without a payment never initializes a new charge; expiry is checked again after payer resolution and bounds the provider context.

`RecoverRefillIntents(ctx, limit)` links newly authorized payments to the durable checkout process and replay receipt. Only captured/reconciled authority outcomes can credit points. `FindCreditByCommand` returns immutable credit receipts even after the lot expires, so a lost acknowledgement cannot mint a replacement or renew its original lifetime.

Before credit, checkout reserves one immutable expiry on the checkout process. Credit-versus-refund decisions use a scoped PostgreSQL settlement lock and reread the actual payment/credit authority. Contenders return `ErrPlacementPending` promptly instead of holding pool connections while waiting for another worker. This prevents a concurrent callback/recovery attempt from both refunding cash and crediting points at the expiry boundary.

If a process crashes after reserving expiry but before the credit commits, and that expiry passes, recovery confirms no credit receipt exists and calls the actual provider refund-once authority for the original payment amount. It creates no expired/extended replacement points. Refund submission remains pending; only actual signed provider settlement completes financial recovery. Unsupported refund authority fails closed. Existing credit receipts win over an expired reservation and remain unchanged.

The actual refund source/process and creation receipt remain durable. No historical financial records are inferred or bulk refunded. These recovery paths make no external provider calls during tests.

```sh
go test -race ./internal/checkout ./internal/wallet ./internal/payment
CHECKOUT_REFILL_INTENT_DATABASE_TEST_URL='postgres://USER@127.0.0.1:PORT/FRESH_DB?sslmode=disable' \
  go test -tags integration -race ./internal/checkout \
  -run '^TestPostgresRefillIntent' -count=1 -v
```

Use a fresh disposable PostgreSQL database. The suites cover seven original authorization/payment/source/credit crash windows plus cross-tenant/country/customer isolation, a payer resolver crossing authorization expiry, eight concurrent initialization and credit attempts, lost expiry-reservation recovery through actual signed refund settlement, and a blocked credit acknowledgement crossing expiry while another settlement attempt runs. They assert one provider initialization/refund as applicable, one immutable points credit or no credit for refunded purchases, preserved original expiry and verified wallet-ledger balances.
