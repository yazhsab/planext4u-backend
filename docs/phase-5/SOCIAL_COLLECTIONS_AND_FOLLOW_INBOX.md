# Private collections and follow request inbox

Customer social entry points now expose collections and incoming private follow requests. The feed has collection/inbox actions and a post-to-collection chooser. The community hub links to the same library. Customers can create collections, page through their collection list and available posts, remove membership, and accept pending follow requests.

New owner-scoped reads:

* `GET /v1/social/collections`
* `GET /v1/social/collections/{collection_id}`
* `GET /v1/social/follow-requests`

Each supports `limit`1..50 (default20) and an opaque keyset cursor bound to tenant, country, customer and resource. Collection summaries disclose no saved post IDs. Content reads apply current publication, private-follow, block and mute rules before limiting; removed/revoked posts stay hidden on every page. Write-command replay responses also redact currently inaccessible references. Collection owners can remove a revoked reference without regaining read access. Responses use `Cache-Control: no-store`.

Existing follow acceptance accepts an optional quoted `If-Match` request ID. The mobile inbox always supplies it and retains one idempotency key per displayed request across uncertain responses. An accepted replay converges without repeating counters/rewards. A blocked/revoked request is not replayed as accepted, and a replacement request requires its own identity. Legacy bodyless callers remain supported.

The existing profile Unblock/Unmute actions now send the backend's canonical `NONE` relationship command. Restoring or restricting a relationship refreshes the authoritative feed; the client does not invent restored access or recreate follows removed by a block.

Social8 adds indexes for owner collection pages and pending follow inbox pages. It does not create historical follow decisions or change private-follow permissions. The real PostgreSQL regression also fixes accepted-follow blocking: result rows from `DELETE RETURNING` must close before decrementing follow counts on that connection.

Mobile screens clear private cached content on backgrounding, ignore late reads after suspension/disposal, refresh on resume and poll current pages every15 seconds while foregrounded. Failed refreshes clear old private content. Collection creation dialogs own their text controller lifecycle. New remote capabilities preserve existing synthetic remote compatibility.

```sh
go test -race ./internal/social ./internal/contracts
SOCIAL_LIBRARY_DATABASE_TEST_URL='postgres://USER@127.0.0.1:PORT/FRESH_DB?sslmode=disable' \
  go test -tags integration -race ./internal/social \
  -run '^TestPostgresSocialLibraryPrivacyPaginationAndRequestReplay$' -count=1 -v
```

Use a dedicated disposable database. Tests cover owned collection/inbox keysets, cross-scope cursor rejection, current private/moderated post visibility, accepted-follow block revocation, safe write replays, request identity replacement, HTTP limits/preconditions, eight concurrent acceptance retries, and unchanged follower counts. Mobile tests cover actual wire preconditions, stable uncertain retries, replacement request identity, pagination, dialog/create/remove/add flows and background/resume revocation.
