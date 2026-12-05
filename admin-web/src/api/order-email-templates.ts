import { z } from "zod";
import { requestJSON, type AdminOperationChange } from "./client";
import type { components } from "./schema.gen";

export const publishOrderEmailAction = "PUBLISH_ORDER_EMAIL_TEMPLATE";
export const orderEmailTarget = "order-confirmation";
export const orderEmailPreviewId = "00000000-0000-4000-8000-000000000001";
const version = z.number().int().min(0).max(1_000_000);
const subject = z.string().min(1).max(240);
const body = z.string().min(1).max(8000);
const draft = z.object({subject, body, expected_active_version: version}).strict();
const history: z.ZodType<components["schemas"]["AdminOrderEmailTemplateHistory"]> = z.object({
  active_version: version,
  items: z.array(z.object({
    version: version.min(1), subject, body,
    change_id: z.string().regex(/^change-[a-f0-9]{64}$/),
    published_at: z.iso.datetime({offset: true}),
  })).max(20),
  next_before: version.min(1).optional(),
});

export function getOrderEmailTemplates(before?: number, signal?: AbortSignal) {
  const path = "/admin/api/v1/support/order-email-templates";
  return requestJSON(before === undefined ? path : `${path}?before=${String(before)}`, history, {signal});
}

export function renderOrderEmail(text: string): string {
  return text.replaceAll("{{order_id}}", orderEmailPreviewId);
}

export function orderEmailDraftError(subject: string, body: string): string {
  const combined = subject + "\n" + body;
  const literal = combined.replaceAll("{{order_id}}", "");
  const utf8 = new TextEncoder();
  if (!subject.trim() || !body.trim()) return "Enter a subject and message.";
  if (/[\r\n]/.test(subject) || combined.includes("\0") || utf8.encode(renderOrderEmail(subject)).length > 240) {
    return "Use a single-line subject of at most 240 bytes after inserting the order ID.";
  }
  if (utf8.encode(body).length > 8000) return "Keep the message within 8,000 bytes.";
  if (!combined.includes("{{order_id}}") || literal.includes("{{") || literal.includes("}}")) {
    return "Use {{order_id}} in the subject or message. It is the only available variable.";
  }
  return "";
}

export function orderEmailPublicationTerms(change: AdminOperationChange) {
  if (change.command.domain !== "SUPPORT" || change.command.action !== publishOrderEmailAction ||
      change.command.target_id !== orderEmailTarget || change.country !== "IN") return undefined;
  const terms = draft.safeParse(change.command.payload).data;
  return terms && !orderEmailDraftError(terms.subject, terms.body) ? terms : undefined;
}
