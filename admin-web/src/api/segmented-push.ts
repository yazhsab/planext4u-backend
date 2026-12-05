import { z } from "zod";
import { requestJSON } from "./client";

export const scheduleBroadcastAction = "SCHEDULE_SEGMENTED_PUSH";
export const cancelBroadcastAction = "CANCEL_SEGMENTED_PUSH";
const revision = z.number().int().positive().max(999_999_999_999_999);
const count = z.number().int().nonnegative();
const instant = z.iso.datetime({offset: true});
const audience = z.object({id: z.uuid(), name: z.string(), revision, membership_revision: revision});
const broadcast = z.object({
  id: z.uuid(), audience_id: z.uuid(), audience_revision: revision, membership_revision: revision,
  member_count: count, due_at: instant, expires_at: instant, created_at: instant,
  cancelled: z.boolean(), subject: z.string(), body: z.string(), targets: count,
  pending: count, accepted: count, suppressed: count, failed: count, unknown: count, stopped: count,
});
export const broadcastDraft = z.object({
  audience_id: z.uuid(), audience_revision: revision, membership_revision: revision,
  subject: z.string(), body: z.string(), scheduled_at: z.union([z.literal(""), z.iso.datetime()]),
}).strict();
export type BroadcastSummary = z.infer<typeof broadcast>;

function page<T>(schema: z.ZodType<T>) {
  return z.object({items: z.array(schema).max(20), next_before: z.uuid().optional()});
}

function path(resource: string, before?: string) {
  const base = `/admin/api/v1/support/${resource}`;
  return before ? `${base}?before=${encodeURIComponent(before)}` : base;
}

export function getBroadcasts(before?: string, signal?: AbortSignal) {
  return requestJSON(path("broadcasts", before), page(broadcast), {signal});
}

export function getBroadcastAudiences(before?: string, signal?: AbortSignal) {
  return requestJSON(path("broadcast-audiences", before), page(audience), {signal});
}

export function validBroadcastCopy(subject: string, body: string) {
  const utf8 = new TextEncoder();
  return subject.trim().length > 0 && body.trim().length > 0 &&
    utf8.encode(subject).length <= 120 && utf8.encode(body).length <= 500 &&
    [subject, body].every((value) =>
      !value.includes("{{") && !value.includes("}}") &&
      !/\p{Cc}/u.test(value));
}
