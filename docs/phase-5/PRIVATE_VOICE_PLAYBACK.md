# Participant-authorized private voice playback

Updated: 2026-11-04.

## Recording and moderation

Native recording is bounded and keeps raw capture only long enough to upload to
private storage. The mobile draft retains asset and moderation job references,
plus stable command keys for ambiguous retries. An upload or moderation timeout
does not require another recording or repeat upload.

A quarantined voice message is stored as `PENDING_REVIEW`, visible only to its
sender. The recipient cannot list or resolve it. Moderation approval atomically
marks it `DELIVERED`; rejection marks it `REMOVED`. Media and message creation
share a row lock, so an approval racing message submission cannot strand a
pending message. Migration `social/000007_pending_voice_messages` adds this state
and refuses rollback while pending messages exist. The app describes pending
review accurately and enables playback only for delivered messages.

Blocking invalidates conversation consent. Removing the block permits a new
request on the existing conversation; it does not restore messaging or calls.
The other participant must accept the new request. Pair-scoped locking serializes
block changes and requests, and reads continue to check current authorization.

## Public domain contract

`POST /v1/social/conversations/{conversation_id}/messages/{message_id}/voice:resolve`
accepts exactly `{}` and returns `{asset_id,url,content_type,expires_at}`. It is a
read-only capability resolution; it does not require an idempotency key. The
response has `Cache-Control: no-store`. Clients must re-resolve for a new Play,
keep the URL only in memory, stop/dispose on expiry/background/logout, and never
include it in telemetry, persistence or an external browser handoff.

The social service checks current tenant/country/customer identity, accepted
conversation membership, both directions of blocking, the exact delivered message,
its sender, the media job's canonical owner, VOICE kind, READY state and retention.
Denied, missing, unrelated, blocked, tombstoned and expired reads are indistinguishable
not-found outcomes. An unavailable resolver fails closed with 503.

An accepted DM is an explicit messaging permission; a private-profile flag alone
does not revoke that consent. Blocking or changing conversation/media state does
revoke issuance of new read capabilities.

## Domain-authorized media read

Both transaction and media load the same protected `MEDIA_PRIVATE_READ_KEY_FILE`
with at least 32 bytes. Transaction constructs `media.NewPrivateReadSigner`, then
`media.NewHTTPPrivateReadResolver` using the existing media service base URL and a
bounded HTTP client, and installs it with `socialService.SetPrivateReadResolver`.
Media constructs the matching signer and installs `service.SetPrivateReadVerifier`.
Do not put this key in mobile configuration or commit it to source control.

The grant stays server-to-server. It is HMAC-bound to the authenticated tenant,
country, requester, canonical upload owner/asset, voice purpose, conversation,
message, audience and expiry. Public callers cannot substitute an owner. Media's
`POST /v1/media/private:resolve` accepts only the signed grant and rechecks actual
asset ownership, country, audio purpose, READY state and metadata before signing.
Other private purposes (identity documents, service evidence or delivery photos)
cannot be read through this voice grant.

The S3 adapter signs an actual private GET for at most 60 seconds and never beyond
social media retention. The signed response forces `private, no-store`, inline
audio content and an allowlisted MIME type. Public catalog presentation resolution
continues to deny voice assets. No fake/public voice URL is created. Missing key,
unsupported signer, processing/metadata mismatch or unsafe HTTP URL fails closed.

A signed GET is a short-lived bearer capability: revocation prevents new grants,
while an already-issued URL can remain valid until its bounded expiry (maximum
60 seconds). Keep clocks synchronized and rotate the shared server key through
protected environment configuration. Private object-store access and provider
acceptance remain deployment gates.

## Verification

Unit/race tests cover requester/tenant/country binding, signature tampering,
owner substitution, retention, deletion, unready/non-voice assets, blocks and
outages. An HTTP bridge test verifies canonical actor forwarding and rejects
owner fields. A real AWS SDK presigner test checks HTTPS, SigV4 query parameters,
45-second expiration, audio MIME and signed no-store response policy without
contacting a live object store. PostgreSQL social tests cover sender/recipient
playback, unrelated actors/scopes, dynamic bidirectional block and expired media
retention after process restart.

A configured private S3/object store and physical-device playback test are required
for live acceptance; source tests do not substitute for that evidence.
