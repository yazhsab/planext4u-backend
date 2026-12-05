import {z} from "zod";
import {requestJSON} from "./client";

const amount=z.number().int().nonnegative();
const payout=z.object({id:z.uuid(),account_id:z.uuid(),account_name:z.string().optional(),application_role:z.enum(["VENDOR","RIDER"]).optional(),bank_reference:z.string().optional(),revision:z.number().int().positive(),amount:z.object({amount_minor:amount,currency:z.string().regex(/^[A-Z]{3}$/)}),status:z.enum(["PENDING_REVIEW","QUEUED","DISPATCHING","UNKNOWN","PENDING","PAID","FAILED","CANCELLED","REQUIRES_REVIEW","RESERVED"]),entry_ids:z.array(z.uuid()),first_approver_id:z.string().optional(),second_approver_id:z.string().optional(),provider_reference:z.string().optional(),settlement_reference:z.string().optional(),verified_paid_minor:amount,requires_reconciliation:z.boolean(),can_cancel:z.boolean(),can_retry:z.boolean(),attempt_count:z.number().int().nonnegative(),created_at:z.string(),updated_at:z.string()});
const page=z.object({items:z.array(payout).max(500),next_cursor:z.string().optional(),provider_configured:z.boolean()});
export type SettlementPayout=z.infer<typeof payout>;
export function getSettlementPayouts(cursor:string,signal?:AbortSignal):Promise<z.infer<typeof page>>{const params=new URLSearchParams({limit:"100"});if(cursor)params.set("cursor",cursor);return requestJSON(`/admin/api/v1/settlements/payouts?${params.toString()}`,page,{signal});}
export function getSettlementPayout(id:string,signal?:AbortSignal):Promise<SettlementPayout>{return requestJSON(`/admin/api/v1/settlements/payouts/${encodeURIComponent(id)}`,payout,{signal});}
