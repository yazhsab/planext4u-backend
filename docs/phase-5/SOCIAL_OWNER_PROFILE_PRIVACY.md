# Owner profile and privacy

The customer reads its own canonical social profile through
`GET /v1/social/me/profile`. New profiles use the authenticated identity display
name and default to private; loading the editor cannot make content public.
Existing profile privacy is preserved by migration9 rather than inferred from
older data. `POST /v1/social/me/profile` requires a stable idempotency key and
numeric `If-Match` revision, and accepts only display_name, bio, an explicit
private boolean and optional avatar_asset_id. The server never accepts client
roles, verification status, counters or a target owner override. Handle,
verification and relationship counts stay authoritative.

An omitted/null avatar value preserves the current binding. Empty removes it;
a replacement must be an actually owned, ready, processed AVATAR asset verified
through the media authority. The native editor stages an uploaded image, waits
for processing and disables Save while uploading. It binds the asset only with
the revisioned profile command, then acknowledges the scoped pending reference.
Private bytes and signed URLs are never included in profile requests or persisted
form commands. Scoped avatar reads recheck the current profile binding and issue
short-lived capabilities with actual dimensions.

Owner edits lock the profile row and increment only the owner-authored revision;
concurrent counter updates cannot be overwritten. Follow decisions share-lock the
current target privacy, so a concurrent owner privacy write cannot race an
unaccepted public follow into private access. Existing accepted followers remain
accepted. Making a profile public does not silently accept older requests.
Current feed, post, collection and ephemeral reads enforce the actual private
flag. Stored Post/Comment command receipts are re-authorized and re-projected
before replay, so a historical success cannot bypass a later privacy change,
block or takedown. Owner edit replay returns current truth and never restores an
older public setting.

The editor loads actual current state, owns its controller lifetimes, retains a
stable command key after an ambiguous response and rejects stale revisions.
Switching private content to public requires a separate concrete confirmation.
Authentication/remote changes invalidate late editor responses. Image capture,
processing and scoped photo display use the companion private visual pipeline.

Apply social migration9 before this runtime. It adds the owner revision and
changes the default for new profile rows only. Rollback refuses to discard owner
profile/privacy decisions. Unit/HTTP tests reject missing privacy and authority
overrides; isolated PostgreSQL covers real identity bootstrap, fresh private
visibility across reads and replays, wrong country, stable receipt replay and
concurrent revision conflicts. Pinned Flutter tests cover exact wire bodies,
private defaults, public confirmation, stable retry keys and Save waiting for an
actual ready avatar before binding and acknowledging its opaque ID. Real-device avatar
capture and provider/scanner acceptance remain release evidence.
