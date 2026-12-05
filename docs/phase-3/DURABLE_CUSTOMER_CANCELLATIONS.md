# Durable customer product cancellations

Customer cancellation commits its source decision and a scoped recovery intent
in one ordering transaction. A worker completes the cancellation using the
immutable checkout/payment/reservation links. No financial operation depends on
an administrator retrying the original HTTP request.

Stock restoration, point reversal and source completion use deterministic keys
derived from the order, bounded independently of the caller's key length.
Provider refunds use `RequestRefundOnce`; an ambiguous or submitted refund stays
pending until actual authority confirms settlement. Whole wallet tenders use an
immutable scoped reversal receipt; a zero external wallet payment requires no
fabricated provider refund. Uncollected cash is cancelled, never refunded.

The order can show cancelled while payment still shows refund pending. That
prevents further fulfillment without falsely claiming funds were received. The
financial intent completes only after authoritative cancellation/refund and
restoration. A signed late capture never revives the source or reuses restored
inventory; compensation submits its refund once.

Migration `ordering/000006_cancellation_recovery` queues new source decisions
only and refuses rollback while history exists. Runtime readiness requires the
intent table. `checkout.Service.RecoverCancellations` is wired into the worker;
verified payment callbacks also apply the same source-owned compensation.

`TestPostgresCustomerCancellationRecoversCrashesAndSignedLateCapture` uses an
isolated PostgreSQL database with the real inventory, order, payment and wallet
services. It covers uncollected cash, captured tender, lost stock/wallet/source
acknowledgements, restart, rejected premature acknowledgements, signed late
capture, actual signed refund settlement and duplicate suppression. It is part
of the fail-closed `make test-authority-integration` gate. Providers are synthetic;
this evidence does not claim live payment-provider acceptance.
