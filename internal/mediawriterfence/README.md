# Provider writer fence attestation

The retained-original broker requires positive evidence from a provider authority operated separately from the broker, restore owner, and checkpoint signer. The authority verifies the exact fenced S3 bucket policy, exclusive recovery-role access, configuration locks and the drain of writes admitted before the fence. It must keep the fence in force through the promised expiry and account for provider requests whose outcome remains ambiguous. The verifier authenticates these assertions. The managed environment supplies and enforces them.

The authority signs `Attestation.SigningBytes()` with Ed25519 and publishes the canonical JSON `Envelope` with a lowercase hex signature. Canonical encoding uses the typed Go JSON field order, no surrounding whitespace, and UTC timestamps. Mount the evidence at an absolute, clean path without symlinks. The verifier accepts one regular 0400 or 0600 file up to 8 KiB. Give the broker only the independently pinned public key and read-only access to the evidence. Keep the signer and pin independently protected from database and provider restore operations.

The signed scope covers the tenant, country, provider namespace and binding, exact fenced policy digest, three IAM role ARNs, original incident and protected checkpoint, source inventory, fresh PENDING checkpoint, durable owner reservation, immutable anchor, exact object key digest, both PENDING receipt digests and the configured lower bound on drain. The object key digest is SHA-256 of the exact UTF-8 key without added whitespace. The owner and the broker derive their expected scope from independent configuration and authenticated state.

The current database lease stays separate from the signed scope. Open the verifier with the exact held attempt digest and deadline, then revalidate the current owner transaction and call `Check` immediately before every provider write. The unchanged evidence can be reopened on a fresh lease for the same durable scope. The old verifier remains bound to its original lease. Both the lease and the signed proof need more than 15 seconds remaining for dispatch. The proof can cover at most five minutes after issuance. File disappearance or replacement stops the current operation. Already-dispatched requests remain the responsibility of the independent provider authority.

India two-object photo recovery uses separate `PhotoScope`, `PhotoAttestation`,
`PhotoEnvelope` and `OpenPhoto` APIs. Its signing domain is
`p4u-media-photo-provider-writer-fence-v1`, followed by a newline. The exact
`UNUSED_DELIVERY_PHOTO` cohort, original and processed key hashes and four
distinct writer roles are mandatory. `WorkerRoleARN` identifies the ordinary
erasure role; `ProcessorRoleARN` identifies the processing writer. The combined
recovery policy fingerprint commits to both buckets. The reader is separate
from all four writers. Photo evidence cannot authorize the signature broker,
and signature evidence cannot authorize photo recovery. Legacy signing bytes
remain unchanged.

The independent issuer's public key must not be copied from, or derived from,
available journal keys, barrier seals or checkpoint verification material.
Possession of those operator inputs must not permit issuing provider fences.
The photo verifier retains the same private-file, replacement, lease, lifetime
and dispatch-margin checks as the signature verifier. A signature authenticates
the issuer's assertions; it does not itself enforce provider fencing.
