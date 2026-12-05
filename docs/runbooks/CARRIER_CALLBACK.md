# Carrier callback listener

The standalone `carrier-callback` process receives canonical shipment events from a verified carrier bridge. Deploy it with the bridge in the same loopback network namespace. The default listener is `127.0.0.1:8095`. The Transaction process uses account and generation identifiers for binding and recovery. The callback signing keys belong only to the callback listener and the trusted bridge.

Apply the carrier migration cohort through Fulfillment 37 before provisioning the listener login. Provision a dedicated PostgreSQL `LOGIN NOINHERIT` role with a password and `SET TRUE, INHERIT FALSE` membership in `planext4u_carrier_callback_runtime`. Its only application privilege comes from that membership. The startup probe checks this privilege boundary and the installed writer fences.

Build with `go build ./cmd/carrier-callback` or use `--build-arg SERVICE_COMMAND=carrier-callback` with the repository Dockerfile. The image runs as UID 65532. Mount the two secret files read-only and make them readable by the process owner, with file mode `0400` or `0600`.

| Setting | Value |
| --- | --- |
| `CARRIER_CALLBACK_ENABLED` | `true` to enable the process. Defaults to `false`. |
| `CARRIER_CALLBACK_DATABASE_URL_FILE` | Path to a private file containing the dedicated login URI. Use `sslmode=verify-full` in staging and production. Local development also supports `sslmode=disable`. |
| `CARRIER_CALLBACK_ACCOUNTS_FILE` | Path to a private JSON array of 1–32 objects with `authority_id`, `generation_id`, `tenant_id`, `country`, and `signing_key_base64`. Keys decode to 32–128 bytes. |
| `HTTP_ADDRESS` | Optional literal loopback host and port. |

Run `carrier-callback check` using the same settings before starting the listener. `GET /readyz` checks the callback grant and writer fences. A live generation in Fulfillment is required for each callback, including a replay.

The bridge posts canonical JSON to `/internal/carrier/callbacks/{authority_id}/{generation_id}` with `X-P4U-Carrier-Issued-At` and `X-P4U-Carrier-Signature`. Sign the exact body using the `p4u-carrier-callback-v1` HMAC contract in `internal/carrier/callback.go`. An exact retry returns the original observation time. Ordering independently acknowledges the durable delivery witness before advancing the order.

## Transaction recovery

`CARRIER_PRODUCT_DELIVERY_ENABLED` defaults to `false`. When enabled, `CARRIER_PRODUCT_GENERATIONS` is a bounded JSON array of authority, generation, tenant, and country identifiers for the current Transaction scope. The worker scans one page of ten per turn and rotates through scopes. Ordering persists the acknowledgement and resumes pending work from the durable callback witness after restart. Transaction rejects settings owned by the two isolated listeners.

The vendor binding adapter consumes a separately approved opaque Ordering approval ID. Activation requires a verified carrier bridge and enabled governed approvals.

## Consignment verification and approval

The separate `carrier-consignment-verifier` process listens on `127.0.0.1:8096` by default. Build it with `go build ./cmd/carrier-consignment-verifier` or `--build-arg SERVICE_COMMAND=carrier-consignment-verifier`. Provision its own PostgreSQL `LOGIN NOINHERIT` credential with `SET TRUE, INHERIT FALSE` membership in `planext4u_carrier_consignment_verifier_runtime`. Apply the governed cohort through Ordering 27, Supply 14, Identity 23, and Admin 11 before configuring the feature.

| Setting | Value |
| --- | --- |
| `CARRIER_CONSIGNMENT_VERIFIER_ENABLED` | `true` enables the verifier. Defaults to `false`. |
| `CARRIER_CONSIGNMENT_VERIFIER_DATABASE_URL_FILE` | Path to a private file containing the isolated login URI. Use `sslmode=verify-full` in staging and production. |
| `CARRIER_CONSIGNMENT_VERIFIER_KEYS_FILE` | Path to a private JSON array with `authority_id`, `generation_id`, `tenant_id`, `country`, `vendor_id`, and `verification_key_base64`. Each key is a pinned 32-byte Ed25519 public key. |
| `CARRIER_CONSIGNMENT_APPROVAL_ENABLED` | `true` enables the governed action on Admin after the owner grant is installed. Defaults to `false`. |

Run `carrier-consignment-verifier check` with the verifier settings. The bridge sends the canonical Ed25519-signed document to `/internal/carrier/consignment-observations/{authority_id}/{generation_id}` with `X-P4U-Carrier-Signature`. The verifier returns an opaque observation receipt. The bridge holds the private key and verifies the provider consignment before signing.

The Admin Operations action `ORDER.APPROVE_CARRIER_CONSIGNMENT` records a review request for the exact order, merchant, optional shipment, order revision, provider account and generation, consignment reference, provider record digest, and verification key digest. An independent authorized reviewer with fresh MFA approves through the existing Operations endpoint. Ordering checks the original captured Checkout payment, current vendor eligibility, and a current signed observation. The approval, reserved observation, and audit commit in one transaction.
