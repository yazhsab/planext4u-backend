# Secure two-party call relay

Updated: 2026-11-04. This implements signaling and credential boundaries, not a
claim that a native media transport or real TURN deployment has been accepted.

The durable social runtime requires a 32-byte `SOCIAL_CALL_RELAY_KEY_FILE` plus an
ICE credential provider before creating calls. Without either dependency call
creation fails closed. Configure the credential bridge with
`SOCIAL_ICE_PROVIDER_URL` and `SOCIAL_ICE_PROVIDER_TOKEN_FILE` together. The base URL
must use HTTPS outside explicit development; redirects are never followed.

The bridge receives an authenticated POST to `/v1/ice-credentials` with
`tenant_id`, `country`, `call_id`, `subject_id` and the maximum `expires_at`.
It returns `ice_servers` (URL arrays and ephemeral username/credential),
`expires_at`, and optionally `transport_policy`. Responses are strict and bounded
to 16 KiB. At least one credentialed TURN/TURNS entry is required. Only
STUN/STUNS/TURN/TURNS URLs with optional UDP/TCP transport are accepted. Credentials
must expire in at most five minutes and no later than the authorized session;
the API always returns `transport_policy: relay`. Nothing is embedded in the
mobile binary, logged, or persisted as plaintext credentials.

## Call and signaling APIs

- Existing POST `/v1/social/conversations/{conversation_id}/calls` creates an
  AUDIO or VIDEO session, initially RINGING. One active call per accepted
  conversation is allowed; idempotent retries return the original session.
- GET `/v1/social/calls/incoming` lists at most 50 current incoming sessions and
  reports `calling_available` to an authenticated Customer. A runtime without
  the relay and ICE provider returns HTTP 200 with `calling_available: false`
  and an empty inbox. The response uses `Cache-Control: no-store`.
- GET `/v1/social/calls/{call_id}` returns current session metadata.
- GET `/v1/social/calls/{call_id}/ice-config` mints scoped ephemeral credentials.
- Existing POST `/v1/social/calls/{call_id}/signals` accepts `{type,payload}` with
  `Idempotency-Key`. Payload is an opaque UTF-8 string up to 16 KiB, including
  actual SDP line breaks or SDK JSON. END has an empty payload.
- GET `/v1/social/calls/{call_id}/signals?after=0` returns only the other peer's
  frames, ordered by `sequence`, up to 50 per page. Its numeric-string
  `next_cursor` is passed as the next `after` value. Own frames are not echoed.

OFFER is initiator-only and must precede ANSWER/ICE. ANSWER is callee-only and is
accepted once. Backend status then becomes ANSWERED: an answer is signaling
acceptance, not proof of a connected media transport. Native peer connection
state alone controls the connected UI. Either party may END. The session is
capped at 256 signals, reserving its final slot for END. Receipt saturation
cannot prevent ending a call. Duplicate command keys cannot mutate payload; repeated
ICE payloads are deduplicated. Another offer/answer cannot be created by waiting
for old cipher rows to expire.

Every operation rechecks tenant/country, accepted two-person conversation
membership, current blocks, and session expiry. Neither direction of a block may
read incoming calls, metadata, credentials or payloads. Unblocking does not
silently restore an accepted conversation. The callee must explicitly accept the
call in the native UI before media capture/answer creation; microphone/camera
permission and application lifecycle cleanup remain native responsibilities.

## Confidentiality and retention

Social migration 6 adds `call_relay_messages`. Payloads are AES-GCM encrypted with
random nonces. Associated data binds tenant, country, call, sender, signal type
and sequence. Command and payload fingerprints are keyed HMACs. No clear SDP,
ICE candidates, peer IP addresses, command keys or TURN credentials are stored.
Server responses use no-store caching.

Relay rows expire after at most two minutes, bounded by call expiry. END removes
prior SDP/ICE rows immediately and leaves only the terminal frame until expiry.
Wire `PurgeCallRelay` into the retention worker. Metadata expiry bounds polling;
clients must close native media when the session ends/expires or authorization
is revoked. Payload decryption failure is reported as a generic temporary
unavailability, never with the payload or cryptographic material.

Migration 6 ends historical CONNECTED records from the old digest-only protocol;
those records never established a deliverable peer handshake. Rollback ends
ANSWERED sessions and removes ephemeral relay rows rather than misrepresenting
signaling as media connectivity. Drain active calls for key rotation/rollback;
new keys cannot decrypt old two-minute ciphertexts.

## Evidence and deployment acceptance

Local unit and isolated PostgreSQL tests verify encryption/context binding,
tamper denial, missing-key failure, offer/answer role order, duplicate/mutated
commands, recipient-only reads, tenant/nonparticipant denial, block revocation,
END deletion and expiry purge. ICE bridge tests verify scoped server credentials,
strict response decoding, redirect denial, fresh expiry, TURN requirement and
relay policy. Race tests cover social and booking services.

Real TURN credentials, two physical peers, permission rejection, incoming calls,
ICE failure/restart, credential expiry/refresh, background interruption and
native audio/video acceptance remain required before release. Do not claim
CONNECTED from a server ANSWERED response or use a fabricated SDP fallback.

Native customer transport now uses flutter_webrtc with fresh metadata before
capture, server-issued relay credentials, remote ICE buffering before SDP, and
explicit incoming acceptance. Capture stops before awaiting END network calls,
on app background/sign-out, and on expiry. Transient permission-dialog inactivity
does not prematurely end a first call. A second local call cannot start while
peer cleanup is still in progress. Android release manifests contain the required
network/audio permissions. Unit/widget/native-adapter fakes verify these paths;
real Android/iOS peers and configured TURN remain unpassed acceptance gates.


## Customer app availability

The app checks for incoming calls when an authenticated Customer enters the
foreground. An available inbox uses the three-second ringing interval. A
disabled inbox checks again after two minutes or on the next foreground
entry. Temporary failures use increasing retry intervals, and account changes
and backgrounding cancel outstanding inbox reads. Conversation call buttons
use the reported availability and the conversation's own permissions. The
message composer remains available in accepted conversations.
