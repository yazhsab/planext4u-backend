import { z } from "zod";

import { requestJSON } from "./client";
import type { components } from "./schema.gen";

export type EmailDeliveryStatus = components["schemas"]["AdminEmailDeliveryStatus"];
export type EmailDelivery = components["schemas"]["AdminEmailDelivery"];
export type EmailReceipt = components["schemas"]["AdminEmailReceipt"];

export const emailDeliveryStatuses = ["QUEUED", "SENDING", "SENT", "DELIVERED", "FAILED", "SUPPRESSED"] as const;

const timestamp = z.iso.datetime({offset: true});
const eventID = z.string().regex(/^msg_[A-Za-z0-9_-]{1,100}$/);
const deliverySchema = z.object({
  id: z.uuid(),
  status: z.enum(emailDeliveryStatuses),
  reason: z.enum([
    "VERIFIED_EMAIL_UNAVAILABLE", "PREFERENCE_DISABLED", "CONSENT_NOT_GRANTED",
    "CONTACTABILITY_AUTHORITY_UNAVAILABLE", "DELIVERY_LEASE_EXPIRED", "INVALID_MESSAGE",
    "PROVIDER_AUTH_FAILED", "PROVIDER_FAILED", "PROVIDER_INVALID_RESPONSE",
    "PROVIDER_NOT_CONFIGURED", "PROVIDER_REJECTED", "PROVIDER_RESULT_UNKNOWN",
    "RATE_LIMITED", "RESEND_BOUNCED", "RESEND_FAILED", "RESEND_SUPPRESSED", "OTHER",
  ]).optional(),
  resend_message_id: z.uuid().optional(),
  needs_review: z.boolean(),
  created_at: timestamp,
  updated_at: timestamp,
});
const listSchema: z.ZodType<components["schemas"]["AdminEmailDeliveryPage"]> = z.object({
  items: z.array(deliverySchema).max(50),
  next_cursor: z.uuid().optional(),
});
const detailSchema: z.ZodType<components["schemas"]["AdminEmailDeliveryDetail"]> = z.object({
  delivery: deliverySchema,
  events: z.array(z.object({
    id: eventID,
    event_type: z.enum(["email.sent", "email.delivered", "email.delivery_delayed", "email.bounced", "email.complained", "email.failed", "email.suppressed"]),
    projected_status: z.enum(["SENT", "DELIVERED", "FAILED"]),
    disposition: z.enum(["APPLIED", "RECORDED", "CONFLICT"]),
    occurred_at: timestamp,
  })).max(50),
  next_cursor: eventID.optional(),
});

const base = "/admin/api/v1/support/email-deliveries";

export type EmailDeliveryFilters = {
  order_id?: string;
  delivery_id?: string;
  status?: EmailDeliveryStatus;
};

export function listEmailDeliveries(filters: EmailDeliveryFilters, cursor?: string, signal?: AbortSignal) {
  const params = new URLSearchParams({limit: "25"});
  for (const [key, value] of Object.entries(filters)) {
    if (value) params.set(key, value);
  }
  if (cursor) params.set("cursor", cursor);
  return requestJSON(`${base}?${params}`, listSchema, {signal});
}

export function getEmailDelivery(id: string, cursor?: string, signal?: AbortSignal) {
  const params = new URLSearchParams({limit: "25"});
  if (cursor) params.set("cursor", cursor);
  return requestJSON(`${base}/${encodeURIComponent(id)}?${params}`, detailSchema, {signal});
}
