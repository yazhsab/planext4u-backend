import {z} from "zod";
import {requestJSON} from "./client";
export const supplierTiers=["LOCAL_BASIC","LOCAL_STANDARD","LOCAL_PREMIUM","PAN_INDIA_BRONZE","PAN_INDIA_SILVER","PAN_INDIA_GOLD","PAN_INDIA_PLATINUM","PAN_INDIA_DIAMOND"] as const;
const policy=z.object({id:z.uuid(),revision:z.number().int().positive(),expected_revision:z.number().int().nonnegative(),version:z.string(),source_kind:z.enum(["FOOD","BOOKING"]),currency:z.string().regex(/^[A-Z]{3}$/),gross_basis:z.enum(["ITEM_SUBTOTAL","FULL_SERVICE_PRICE"]),tax_treatment:z.literal("PRD_NO_SUPPLIER_WITHHOLDING"),tier_rates:z.array(z.object({tier:z.enum(supplierTiers),commission_basis_points:z.number().int().min(0).max(10000),wallet_redemption_basis_points:z.number().int().min(0).max(10000).optional()})).min(1).max(8),active:z.boolean(),published_at:z.string(),change_id:z.string()});
const workspace=z.object({country:z.string(),policies:z.array(policy).max(2),unavailable_sources:z.array(z.enum(["FOOD","BOOKING"])).max(2),snapshot_at:z.string()});
export type SupplierPolicy=z.infer<typeof policy>;
export function getSupplierPolicies(signal?:AbortSignal):Promise<z.infer<typeof workspace>>{return requestJSON("/admin/api/v1/settlements/supplier-policies",workspace,{signal});}
