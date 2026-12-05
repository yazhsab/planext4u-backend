# Local payment and wallet restore rehearsals

## Synchronous streaming failover

Run from the backend repository as a non-root user. Put `initdb`, `pg_ctl`,
`pg_basebackup`, `pg_verifybackup`, and `pg_waldump` from the same PostgreSQL
release on `PATH`. The test starts two password-protected temporary clusters
bound to loopback and uses a generated replication login.

```sh
P4U_RUN_PAYMENT_STREAMING_FAILOVER=1 \
  go test -race -tags=integration -count=1 -timeout=5m -v \
    -run '^TestPostgresCheckoutPaymentStreamingFailoverRehearsal$' ./internal/checkout
```

The gate verifies the physical base backup, starts a read-only streaming
standby and waits for synchronous `remote_apply` before committing the
synthetic captures. It waits until the standby replays the primary's final
acknowledged WAL position, stops the primary in immediate mode, and checks that
its process and database endpoint are unavailable before promoting the standby.
The promoted cluster must be writable on a new timeline and preserve the
payment, checkout, outbox, wallet and migration snapshot at the acknowledged
commit boundary.

Fresh restricted services on the promoted cluster recover two outcomes. One
already committed its wallet credit before losing its acknowledgement, so the
worker respects the restored lease and later acknowledges the original credit
without duplicating it. The second receives its first credit. Both retain their
purchased expiry, the wallet reconciles, and the worker uses no payment
provider client. The test verifies that the original database endpoint stays
down through recovery.

`P4U_PAYMENT_STREAMING_FAILOVER` records the standby setup, promotion and
verified worker recovery times, the acknowledged WAL position and the timeline
change. The local measurement uses operator-directed fencing and promotion, a
separate loopback endpoint, synthetic data and an advanced fixture clock for
lease expiry. Managed database failover, application endpoint routing, regional
loss and production recovery objectives require deployment-environment tests.

## Point-in-time recovery from archived WAL

Use the same major version of PostgreSQL server and client tools. The test
requires `initdb`, `pg_ctl`, `pg_basebackup`, and `pg_verifybackup` on `PATH`.
It starts two password-protected PostgreSQL clusters bound to loopback. No
database URL or existing cluster is required.

```sh
P4U_RUN_PITR_REHEARSAL=1 \
  go test -race -tags=integration -count=1 -timeout=5m -v \
    -run '^TestPostgresCheckoutPaymentPITRRehearsal$' ./internal/checkout
```

The test verifies a physical base backup taken before the two synthetic
captures. The backup contains no streamed WAL. The source archives the WAL
through a named restore point and a later, committed third capture. The
target can replay only the private local archive. The test requires PostgreSQL
to report archive replay, stop at the exact restore-point LSN, and promote to
a new timeline. The third capture must be absent from the promoted database.

The promoted database then runs the same restricted payment and wallet worker
checks as the logical restore. Both earlier captures must recover once, the
original credit and expiry must survive replay, and the worker must respect
the restored lease. The test stops both clusters and removes the private
temporary data. `P4U_PITR_REHEARSAL` records backup time, restore time, and time
through verified worker recovery. These measurements use synthetic data and
an advanced fixture clock for lease expiry.

## Logical backup and restore

Run from the backend repository with Go and compatible PostgreSQL `pg_dump` and
`pg_restore` clients on `PATH`. Start a separate local PostgreSQL cluster and
create an empty `planext4u_test` database. Set `P4U_RESTORE_REHEARSAL_DATABASE_URL`
to its authorized loopback connection. The gate rejects other database names
and clusters with additional application databases. Its maintenance login must
be able to create and drop disposable databases and install the repository
migrations, including cluster-wide test roles.

```sh
test -n "${P4U_RESTORE_REHEARSAL_DATABASE_URL:-}" && \
  go test -race -tags=integration -count=1 -timeout=5m -v \
    -run '^Test(PostgresCheckoutPaymentRestoreRehearsal|LocalRestoreURLRejectsUnsafeTargets)$' \
    ./internal/checkout
```

The rehearsal creates separate randomly named source and restore databases. It
installs the migrations and two synthetic signed captures in the source. One
capture already credited the wallet but has a missing acknowledgment and an
outstanding payment-outbox lease. The other capture still needs its first
credit. The source snapshot and archive use read-only transactions. The archive
is private and temporary. `pg_restore` applies it to the empty target with
ownership and grants preserved.

Before recovery, the gate compares the restored migration ledger, captured
payments, outbox, checkout intents, and wallet state to the source. Fresh
payment, checkout, and wallet services use restored runtime roles. A payment
role read of the wallet ledger must be denied. The worker acknowledges the
unleased outcome first and respects the outstanding lease. The fixture clock
then advances past the lease. The original credit retains its ID and expiry,
the pending capture gets its purchased points and expiry, and the two outcome
generations acknowledge exactly once. The source snapshot must still match.
The restored services have no provider client or credentials.

A successful run prints `P4U_RESTORE_REHEARSAL` with archive size and digest,
dump and restore timing, and time through verified worker recovery. The two
generated databases must be removed for the test to pass. The elapsed timing
uses a synthetic clock advance for the lease and is a local measurement.

The release process separately verifies protected laptop backups and rollback.
Production acceptance requires approved deployment backups, production-equivalent
point-in-time restore and failover exercises, and measured domain recovery objectives. See the
[capacity and SLO model](../phase-1/CAPACITY_SLO_MODEL.md).
