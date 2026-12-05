import {z} from "zod";
import {requestJSON} from "./client";
import {advertisingCashChangeID,advertisingCashReferencePattern} from "./advertising";

const whole=z.number().int().nonnegative().max(Number.MAX_SAFE_INTEGER);
const minor=z.string().regex(/^(0|[1-9][0-9]{0,18})$/).refine(value=>BigInt(value)<=9223372036854775807n);
const currency=z.string().regex(/^[A-Z]{3}$/);
const postal=z.string().regex(/^[0-9]{4,10}$/);
export const geographicAllocationAction="ATTRIBUTE_AD_GEOGRAPHIC_REVENUE";
export const geographicAllocationEvidence=z.strictObject({allocation_reference:z.string().regex(advertisingCashReferencePattern),expected_revision:whole.max(Number.MAX_SAFE_INTEGER-1),binding_sha256:z.string().regex(/^[a-f0-9]{64}$/)});
const status=z.object({original_change_id:advertisingCashChangeID,revision:whole,change_id:advertisingCashChangeID.optional(),currency,original_minor:minor,net_minor:minor,cash_current:z.boolean(),line_count:whole});
const summary=z.object({change_id:advertisingCashChangeID,revision:whole.positive(),currency,net_amount_minor:minor,line_count:whole.positive(),current:z.boolean(),recorded_at:z.iso.datetime({offset:true})});
const line=z.object({source_id:z.uuid(),postal_code:postal,amount_minor:minor,currency});
const page=z.object({status,items:z.array(summary).max(50),next_before_change_id:advertisingCashChangeID.optional(),configured:z.boolean()});
const lines=z.object({items:z.array(line).max(50),next_after_postal_code:postal.optional()});
export type AdvertisingGeographicPage=z.infer<typeof page>;
export type AdvertisingGeographicSummary=z.infer<typeof summary>;
export function getAdvertisingGeographicHistory(original:string,before:string,signal?:AbortSignal){
 const query=new URLSearchParams({original_change_id:original});if(before)query.set("before_change_id",before);
 return requestJSON(`/admin/api/v1/advertising/geographic-allocations?${query}`,page,{signal});
}
export function getAdvertisingGeographicSources(original:string,change:string,after:string,signal?:AbortSignal){
 const query=new URLSearchParams({original_change_id:original,change_id:change});if(after)query.set("after_postal_code",after);
 return requestJSON(`/admin/api/v1/advertising/geographic-sources?${query}`,lines,{signal});
}
export function displayGeographicMoney(value:string,currency:string){
 const format=new Intl.NumberFormat("en",{style:"currency",currency,currencyDisplay:"code"});
 const digits=format.resolvedOptions().maximumFractionDigits??0,amount=BigInt(value),divisor=10n**BigInt(digits);
 const fraction=(amount%divisor).toString().padStart(digits,"0");
 return format.formatToParts(amount/divisor).map(part=>part.type==="fraction"?fraction:part.value).join("");
}
