import {z} from "zod";
import {requestJSON} from "./client";

const line = z.object({
  variant_id: z.uuid(), expected_revision: z.number().int().positive(), result_revision: z.number().int().positive(),
  previous_quantity: z.number().int().nonnegative(), counted_quantity: z.number().int().nonnegative(),
  delta: z.number().int(), journal_id: z.number().int().positive().optional(),
}).refine(v => v.delta === v.counted_quantity - v.previous_quantity && v.result_revision === v.expected_revision + 1 && (v.delta === 0 ? v.journal_id === undefined : v.journal_id !== undefined), "The physical-count audit line is inconsistent.");
const receipt = z.object({
  id: z.number().int().positive(), change_id: z.string(), facility_id: z.uuid(), reference: z.string(),
  evidence_reference: z.string(), count_scope: z.literal("UNALLOCATED_SHELF"), expected_facility_revision: z.number().int().positive(),
  observed_at: z.iso.datetime({offset: true}), created_at: z.iso.datetime({offset: true}), requested_by: z.uuid(), approved_by: z.uuid(), reason: z.string(),
  lines: z.array(line).min(1).max(100),
}).refine(v => v.requested_by !== v.approved_by, "The physical count needs an independent reviewer.");
const page = z.object({items: z.array(receipt).max(100), next_cursor: z.number().int().positive().optional(), has_more: z.boolean()})
  .refine(v => !v.has_more || v.next_cursor !== undefined, "The count history cursor is missing.");
export type FacilityCycleCount = z.infer<typeof receipt>;
export function getFacilityCycleCounts(facilityID: string, cursor: number, signal?: AbortSignal): Promise<z.infer<typeof page>> {
  z.uuid().parse(facilityID);
  z.number().int().nonnegative().parse(cursor);
  const params = new URLSearchParams({limit: "100"});
  if (cursor) params.set("cursor", String(cursor));
  return requestJSON(`/admin/api/v1/organization/facilities/${encodeURIComponent(facilityID)}/cycle-counts?${params.toString()}`, page, {signal});
}
