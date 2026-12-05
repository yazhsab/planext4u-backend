# Governed catalog discounts

PRD section 3.3 assigns campaign and discount management to PromotionManager.
This package bridges that authority to the existing single-code catalog quote
engine. It does not create campaign spending, stacking, subsidy or recipient
reward rules that the PRD has not defined.

## Administration

`GET /admin/api/v1/promotions` returns a bounded scoped library. `GET
/admin/api/v1/promotions/{promotion_id}` returns the exact saved campaign, so a
new UUID outside the current page can be reviewed without guessing its revision.
Both responses require campaign capability plus current `COMMUNICATIONS:READ`
and exclude requester/reviewer identifiers. They are `no-store` responses.

The existing operations endpoint accepts `CAMPAIGN` commands:

* `UPSERT`: `{expected_revision, terms}` saves an immutable draft. It requires
  current `COMMUNICATIONS:CREATE` and `UPDATE` and fresh MFA.
* `ACTIVATE`: `{expected_revision, expected_draft_revision, draft_fingerprint}`
  independently approves that exact draft.
* `PAUSE`: `{expected_revision}` stops future authorizations.

Activation and pause require independent approval and current
`COMMUNICATIONS:PUBLISH`. The original requester and the approver are rechecked
on the held mutation transaction after policy locks; MFA freshness is rechecked
against database time after waits. A draft edit cannot change the active terms.
Every reactivation has a new publication identity. Expired terms cannot be
activated. Exact committed command receipts support lost-acknowledgement replay.

All monetary fields and start/end times are explicit. Zero maximum discount
means no extra per-order cap. There are no seeded discounts or published offers.

## Checkout and recovery

Only the independently published exact scope, currency, code and revision can
produce a governed quote. The existing floor rounding and original line
allocation determine the discount. Each vendor's discounted proceeds must cover
its purchased commission; no negative payable or guessed platform subsidy is
authorized. The original authority proof is private and remains in the durable
quote/intent, outside the public quote DTO.

New placement revalidates that proof after geography/participant/facility waits.
The commerce-owned insertion trigger checks database time at the actual first
durable authorization. Under the original command lock, a definite expired,
paused or changed promotion creates a zero-effect `CANCELLED` intent and returns
the existing `CHECKOUT_PLACEMENT_CANCELLED` receipt. A delayed original request
cannot overwrite it. Database/grant outages are not definite refusals and never
create a cancellation receipt. Already accepted intents always win lookup and
recover their exact original discount and tender after pause or revision.

Returns use the existing verified original unit allocations for bank, points
and monetary-wallet refunds. A partial return does not invent retained cost or
margin authority: revenue/payables remain subject to the existing source and
retained-return reconciliation rules.

## Pairing and default-off compatibility

Apply commerce migration 13 and deploy the paired admin and transaction binaries
before enabling `PROMOTIONS_ENABLED=true` in both. Readiness verifies actual
reader/writer privileges and the first-authorization trigger. Invalid flag values
fail startup. No external provider credentials are needed for promotion policy.

Before the first governed publication, OFF preserves the legacy campaign
executor and original legacy quote/recovery behavior. The governed workspace is
explicitly disabled. A persisted publication scope is a compatibility boundary:
OFF startup/readiness refuses a downgrade after publication, including after a
pause. A running legacy consumer also refuses new discounts in a scope that has
crossed that boundary. Keep the paired feature enabled to manage or pause those
campaigns; do not revive coincident legacy codes by switching consumers back.
Previously authorized intents continue their original recovery path.

The migration never adopts old `commerce.promotions` rows or vendor BOOST
drafts. Rollback refuses to discard any governed draft/command history. Use a
compatible forward deployment after accepting governed authorizations.
