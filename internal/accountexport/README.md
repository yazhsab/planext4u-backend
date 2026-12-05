# Account export lifecycle

The coordinator creates bounded selected-country/shared-account archives. Data
selection and decryption stay with their owning service. Generated pages and ZIP
parts are encrypted separately from the source records; the public manifest
excludes delegated credentials and private pagination cursors.

Cleanup retires generated artifacts when their technical expiry is reached or
the exact tenant/account is missing, disabled or effectively deleted. A future
scheduled deletion, a cancelled deletion or session revocation alone does not
retire an otherwise available account's export. Account closure is global, so
the cleanup criterion is independent of the job's selected country.

Retirement changes only export metadata: status, credential/lease clearance,
error reason and an append-only event. Original job scope, creation/cutoff,
maximum expiry, required datasets and command receipts remain immutable. Existing
database lease fencing and filesystem tombstones prevent an old worker from
recreating retired data. Source account, communication and financial records
are never erased by this worker; no legal retention period is inferred.

A retired job remains eligible for cleanup after account reactivation. Storage
failures retain its cleanup obligation. Its admission slot is released only
after deletion is acknowledged, preventing repeated early retirements from
bypassing the configured storage bound. A completed copy explicitly saved by
the user is outside this worker and cannot be revoked or deleted by it.

Retirement reads only scalar scope and lifecycle facts. Malformed generation
progress or archive metadata cannot prevent cleanup of unavailable accounts.

The integration gate uses a restricted runtime and real encrypted storage to
cover closure states, corrupt progress, same-account jobs across countries,
retained states, failed cleanup/restart after reactivation, original-bound
preservation, quota release and a blocked in-flight worker.
