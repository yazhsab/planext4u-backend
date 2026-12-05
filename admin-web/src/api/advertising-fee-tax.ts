import {z} from "zod";
import {requestJSON} from "./client";
import {advertisingCashChangeID,advertisingCashReferencePattern} from "./advertising";

export const advertisingFeeTaxAction="RECONCILE_AD_FEE_TAX_STATEMENT";
const reference=z.string().regex(advertisingCashReferencePattern),digest=z.string().regex(/^[a-f0-9]{64}$/);
const revision=z.number().int().min(0).max(10000),time=z.iso.datetime({offset:true});
const amount=z.string().regex(/^(0|[1-9][0-9]{0,15})$/).refine(v=>BigInt(v)<=BigInt(Number.MAX_SAFE_INTEGER));
const receipt=z.strictObject({change_id:advertisingCashChangeID,original_change_id:advertisingCashChangeID,revision:revision.refine(v=>v>0),provider:reference,currency:z.literal("INR"),policy_id:digest,recognition_basis:z.literal("NET_SETTLED_CASH"),
 gross_amount_minor:amount,cash_amount_minor:amount,original_accounting_minor:amount,fee_expense_minor:amount,tax_expense_minor:amount,tax_receivable_minor:amount,statement_finalized_at:time,confirmed_at:time,recorded_at:time,
}).refine(v=>BigInt(v.original_accounting_minor)>0n&&BigInt(v.cash_amount_minor)<=BigInt(v.original_accounting_minor)&&BigInt(v.gross_amount_minor)===BigInt(v.original_accounting_minor)+BigInt(v.fee_expense_minor)+BigInt(v.tax_expense_minor)+BigInt(v.tax_receivable_minor),"Unverified accounting components");
const page=z.strictObject({configured:z.boolean(),current_revision:revision,current_change_id:advertisingCashChangeID.optional(),items:z.array(receipt).max(50),next_before_change_id:advertisingCashChangeID.optional()}).refine(v=>{
 if(v.current_revision===0)return !v.current_change_id&&v.items.length===0&&!v.next_before_change_id;
 return !!v.current_change_id&&new Set(v.items.map(x=>x.change_id)).size===v.items.length&&new Set(v.items.map(x=>x.revision)).size===v.items.length&&v.items.every((x,i)=>x.revision<=v.current_revision&&(i===0||x.revision<(v.items[i-1]?.revision??0))&&(x.revision!==v.current_revision||x.change_id===v.current_change_id));
},"Unverified fee revision history");
const charge=z.strictObject({id:digest,kind:z.enum(["FEE","TAX"]),treatment:z.enum(["EXPENSE","RECOVERABLE_ASSET"]),tax_jurisdiction:z.string().regex(/^[A-Z]{2}$/).optional(),document_id:digest,amount_minor:amount.refine(v=>BigInt(v)>0n),assessed_at:time}).refine(v=>v.kind==="FEE"?v.treatment==="EXPENSE"&&v.tax_jurisdiction===undefined:v.tax_jurisdiction!==undefined,"Unverified charge classification");
const charges=z.strictObject({change_id:advertisingCashChangeID,items:z.array(charge).max(50)}).refine(v=>new Set(v.items.map(x=>x.id)).size===v.items.length);
export const advertisingFeeTaxOperationEvidence=z.strictObject({statement_reference:reference,account_confirmation_reference:reference,expected_revision:revision.refine(v=>v<10000),binding_sha256:digest});
export type AdvertisingFeeTaxPage=z.infer<typeof page>;
export type AdvertisingFeeTaxReceipt=z.infer<typeof receipt>;
export async function getAdvertisingFeeTax(original:string,before="",signal?:AbortSignal){
 const query=new URLSearchParams({original_change_id:original});if(before)query.set("before_change_id",before);
 return requestJSON(`/admin/api/v1/advertising/fee-tax-statements?${query}`,page.refine(v=>v.items.every(x=>x.original_change_id===original)&&(before!==""||v.current_revision===0||v.items[0]?.change_id===v.current_change_id)),{signal});
}
export function getAdvertisingFeeTaxCharges(change:string,signal?:AbortSignal){return requestJSON(`/admin/api/v1/advertising/fee-tax-statements/${encodeURIComponent(change)}/charges`,charges.refine(v=>v.change_id===change),{signal});}
