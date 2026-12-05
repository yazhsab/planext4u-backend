import {z} from "zod";
import {requestJSON} from "./client";

const minor = z.number().int().nonnegative();
const policy = z.object({
  id: z.uuid(), revision: z.number().int().positive(), currency: z.string().regex(/^[A-Z]{3}$/),
  enabled: z.boolean(), base_earning_minor: minor, per_km_minor: minor,
  maximum_earning_minor: minor.positive(), otp_ttl_seconds: z.number().int().min(300).max(86400),
});
const workspace = z.object({
  country: z.string(), policies: z.array(policy).max(100), has_more: z.boolean(),
  jobs: z.array(z.object({
    id: z.uuid(), order_id: z.uuid(), shipment_id: z.uuid().optional(), task_id: z.uuid().optional(),
    state: z.string(), setup_reason: z.string().optional(), attempts: z.number().int().nonnegative(),
    created_at: z.string(), updated_at: z.string(),
  })).max(500),
});
export type DeliveryPolicy = z.infer<typeof policy>;
export function getDeliveryPolicy(signal?: AbortSignal): Promise<z.infer<typeof workspace>> {
  return requestJSON("/admin/api/v1/settlements/delivery-policy", workspace, {signal});
}
