# First-expired identity document erasure

Media migration 10 extends the exact-key version purge to restricted identity documents that expired at version 2. An eligible row has the canonical original key and one matching upload session whose completed timestamp is at or after expiry and within the approved retention cutoff. The row has no ready, processing, resource, or cleanup evidence. The existing hard upload drain applies before provider access.

The first update can record expiry or admit the scanner. A document that expired in that first update has never been ready, so it could not pass a vendor or rider reference check. Later expiry can follow scanner admission. Rejection can race a provider delete from the completion request or another admitted scan. Ready documents can have active or in-flight references in supply and fulfillment. Those states require separate owner evidence.

Every approval freezes its own keys. A newer policy can reapprove the same incomplete round. Once that round completes, a separate independently approved action may select newly eligible originals for the exact scope, including first-expired rows that migration 9 left in place. Replaying an earlier approval returns its existing round without adding keys. Downgrade waits for enqueue and preserves recorded expanded authority.

The PostgreSQL gate exercises migration 9 to 10 and the owner fences. The separate local MinIO gate uses actual versioned storage to verify that a retention cutoff preserves both data versions and a delete marker, and that independent reapproval erases the exact key while preserving its neighbor.
