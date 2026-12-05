# Private account-export artifacts

`Store` implements `accountexport.ArtifactStore`; `Cipher` implements the separate
delegation-credential interface. Both use a dedicated versioned AES-256-GCM key
ring. The active key writes new envelopes; retained versions read existing jobs.
Envelope version, key version, tenant, country, subject, job, purpose and object
reference are authenticated. Credentials additionally bind the exact session and
credential revision. Domain decryption keys are never loaded here.

The configured filesystem directory must be private (`0700`). `os.Root` anchors
all access; caller identifiers never become filesystem paths. Job directories
carry an encrypted scope seal. Complete encrypted files are published by an
exclusive atomic link after file synchronization. Existing pages are immutable;
repeated writes recover the original receipt rather than refetching changed data.

Sealing requires every declared dataset, contiguous page indexes, exact receipts,
matching schema/cutoff and a complete cursor chain. The public ZIP contains
`manifest.json` and one JSONL file per dataset. Its manifest describes field
definitions, exclusions, membership/scope semantics, counts and data checksums.
Private request/next cursors and delegated credentials are excluded. The archive
is encrypted in one-MiB parts; no plaintext temporary ZIP is written. An opening
read verifies all encrypted parts and the whole length/checksum before returning
a download reader. The coordinator must recheck current authority before serving
it. Readers must be closed.

Technical limits are 100 records per source page, a bounded private page envelope,
4,096 pages, 512 MiB of uncompressed page envelopes and 32 MiB of compressed ZIP.
An exceeded bound returns an error and never publishes a truncated artifact.
These limits do not prescribe retention of source account or financial records.
The coordinator enforces expiry with its database clock; this storage layer
returns expiry metadata and never substitutes the host clock for authorization.

Cleanup writes a durable opaque per-job tombstone before removing its encrypted
directory. Job IDs cannot be reused. Later writes/seals fail, including a writer
already in flight in another store instance. Cleanup requires no retired
decryption key. It removes only generated export artifacts, never source records.

Validation covers readable ZIP contents, public-manifest sanitization, ciphertext
at rest, restart/lost-ack replay, cross-scope/session/revision/key-version binding,
rotation, corrupt archive rejection, incomplete datasets, filesystem permissions
and symlinks, concurrent/late writes, retired-key cleanup and the complete
compressed-size boundary under the race detector.
