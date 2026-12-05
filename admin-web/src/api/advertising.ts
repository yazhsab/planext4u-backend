import {z} from "zod";
import {requestJSON} from "./client";
const whole=z.number().int().nonnegative().max(Number.MAX_SAFE_INTEGER);
const decimal=z.string().regex(/^-?(0|[1-9][0-9]*)$/);
const date=z.string().regex(/^\d{4}-\d{2}-\d{2}$/);
const time=z.iso.datetime({offset:true});
export const bannerSlots=["HOME_BANNER","SOCIAL_FEED_BANNER","CLASSIFIEDS_BANNER","CATALOG_BANNER","SERVICE_DIRECTORY_BANNER"] as const;
const terms=z.object({expected_revision:whole,platform:z.enum(["Android","iOS"]),application_scope:z.literal("CUSTOMER"),placement:z.enum(bannerSlots),enabled:z.boolean(),publisher_id:z.string(),app_id:z.string(),ad_unit_id:z.string(),format:z.string(),currency:z.string().regex(/^[A-Z]{3}$/),reporting_time_zone:z.string(),advertising_consent_policy_version:z.string(),analytics_consent_policy_version:z.string(),diagnostic_daily_limit:whole,diagnostic_retention_days:whole});
const policy=z.object({id:z.uuid(),tenant_id:z.uuid(),country:z.string(),revision:whole,terms,created_at:time});
const request=z.object({publisher_id:z.string(),app_id:z.string(),platform:z.enum(["Android","iOS"]),country:z.string(),currency:z.string(),start_date:date,end_date:date});
const performance = z.object({
  impression_ctr_basis_points: z.string().max(26).regex(/^(0|[1-9][0-9]*)$/),
  estimated_ecpm_micros: z.string().max(26).regex(/^(0|[1-9][0-9]*|-[1-9][0-9]*)$/),
});
const report=z.object({id:z.uuid(),policy_id:z.uuid(),policy_revision:whole,request,reporting_time_zone:z.string(),rows:z.array(z.object({date,app_id:z.string(),platform:z.string(),country:z.string(),impressions:decimal,clicks:decimal,estimated_earnings_micros:decimal})).max(31),impressions:decimal,clicks:decimal,estimated_earnings_micros:decimal,warning_types:z.array(z.string()),matching_row_count:decimal,complete:z.boolean(),evidence_sha256:z.string().regex(/^[a-f0-9]{64}$/),basis:z.literal("GOOGLE_REPORTED_ESTIMATE"),recognized_revenue:z.literal(false),retrieved_at:time,supersedes_batch_id:z.uuid().optional(),performance:performance.nullish()});
const workspace=z.object({provider_configured:z.boolean(),diagnostics_configured:z.boolean(),report_state:z.string(),policies_truncated:z.boolean(),reports_truncated:z.boolean(),imports_truncated:z.boolean(),diagnostics_truncated:z.boolean(),policies:z.array(z.object({policy,verification_state:z.string(),verified_at:time.nullable().optional(),verification_expires_at:time.nullable().optional(),last_error:z.string().optional()})).max(100),reports:z.array(report).max(50),imports:z.array(z.object({command_id:z.string(),policy_id:z.uuid(),policy_revision:whole,state:z.enum(["PENDING","FAILED","IMPORTED"]),last_error:z.string().optional(),batch_id:z.uuid().optional(),updated_at:time})).max(50),diagnostics:z.array(z.object({policy_id:z.uuid(),policy_revision:whole,day:date,event_kind:z.enum(["REQUESTED","LOADED","IMPRESSION","CLICK","LOAD_FAILED"]),count:whole,basis:z.literal("UNVERIFIED_SDK_DIAGNOSTIC")})).max(500),reports_basis:z.literal("GOOGLE_REPORTED_ESTIMATE"),recognized_revenue:z.literal(false)});
const scenario=z.object({projected_clicks:whole,impression_projection_micros:decimal,click_projection_micros:decimal,combined_projection_micros:decimal,currency:z.string(),basis:z.literal("INDEPENDENT_CPM_AND_CPC_SCENARIO"),recognized_revenue:z.literal(false)});
export const advertisingCashReceiptAction="RECONCILE_AD_CASH_RECEIPT";
export const advertisingCashReceiptTarget="advertising-cash-receipt";
export const advertisingCashAdjustmentAction="RECONCILE_AD_CASH_ADJUSTMENT";
export const advertisingCashNettingAction="RECONCILE_AD_CASH_NETTING";
export const advertisingZeroCashAction="RECONCILE_AD_ZERO_CASH_SETTLEMENT";
export const advertisingZeroCashTarget="advertising-zero-cash-settlement";
export const advertisingSplitCreditAction="RECONCILE_AD_SPLIT_CREDIT_SETTLEMENT";
export const advertisingSplitDebitAction="RECONCILE_AD_SPLIT_CREDIT_DEBIT";
export const advertisingSplitCreditTarget="advertising-split-credit-settlement";
export const advertisingCashReferencePattern=/^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$/;
export const advertisingCashChangeID=z.string().regex(/^change-[a-f0-9]{64}$/);
const cashEntry=z.object({
  id:advertisingCashChangeID, change_id:advertisingCashChangeID,
  provider:z.string().regex(advertisingCashReferencePattern), currency:z.string().regex(/^[A-Z]{3}$/),
  amount_minor:z.string().regex(/^[1-9][0-9]{0,18}$/),
  finalized_at:time, settled_at:time, recorded_at:time,
});
const cashTotal=z.string().regex(/^(0|[1-9][0-9]{0,18})$/);
const cashReceipt=cashEntry.extend({adjusted_amount_minor:cashTotal.optional(),net_amount_minor:cashTotal.optional(),netted_in_amount_minor:cashTotal.optional(),gross_amount_minor:cashTotal.optional()});
const cashReceipts=z.object({
  configured:z.boolean(), adjustments_configured:z.boolean().optional(), netting_configured:z.boolean().optional(), netting_history_available:z.boolean().optional(), items:z.array(cashReceipt).max(50),
  next_before_change_id:advertisingCashChangeID.optional(),
});
const cashAdjustments=z.object({
  items:z.array(cashEntry).max(50), next_before_change_id:advertisingCashChangeID.optional(),
});
export const advertisingCashOperationEvidence=z.strictObject({
  remittance_reference:z.string().regex(advertisingCashReferencePattern),
  bank_movement_reference:z.string().regex(advertisingCashReferencePattern),
  binding_sha256:z.string().regex(/^[a-f0-9]{64}$/).optional(),
});
export const advertisingCashAdjustmentEvidence=z.strictObject({
  publisher_adjustment_reference:z.string().regex(advertisingCashReferencePattern),
  bank_debit_reference:z.string().regex(advertisingCashReferencePattern),
  binding_sha256:z.string().regex(/^[a-f0-9]{64}$/),
});
export const advertisingSplitDebitEvidence=advertisingCashAdjustmentEvidence;
export const advertisingCashNettingEvidence=z.strictObject({
  remittance_reference:z.string().regex(advertisingCashReferencePattern),
  bank_movement_reference:z.string().regex(advertisingCashReferencePattern),
  binding_sha256:z.string().regex(/^[a-f0-9]{64}$/),
});
export const advertisingZeroCashEvidence=z.strictObject({publisher_settlement_reference:z.string().regex(advertisingCashReferencePattern),account_confirmation_reference:z.string().regex(advertisingCashReferencePattern),binding_sha256:z.string().regex(/^[a-f0-9]{64}$/)});
const zeroCashPage=z.object({configured:z.boolean(),items:z.array(z.object({id:advertisingCashChangeID,change_id:advertisingCashChangeID,kind:z.literal("ZERO_CASH_SETTLEMENT"),provider:z.string().regex(advertisingCashReferencePattern),currency:z.literal("INR"),cash_amount_minor:z.literal("0"),gross_amount_minor:cashTotal,remaining_amount_minor:cashTotal,finalized_at:time,confirmed_at:time,recorded_at:time})).max(50),next_before_change_id:advertisingCashChangeID.optional()});
export function getAdvertisingZeroCash(before:string,signal?:AbortSignal){return requestJSON(`/admin/api/v1/advertising/zero-cash-settlements${before?`?${new URLSearchParams({before_change_id:before}).toString()}`:""}`,zeroCashPage,{signal});}
export const advertisingSplitCreditEvidence=z.strictObject({publisher_remittance_reference:z.string().regex(advertisingCashReferencePattern),account_confirmation_reference:z.string().regex(advertisingCashReferencePattern),binding_sha256:z.string().regex(/^[a-f0-9]{64}$/)});
const splitCreditItem=z.object({id:advertisingCashChangeID,change_id:advertisingCashChangeID,kind:z.literal("SPLIT_CREDIT_SETTLEMENT"),provider:z.string().regex(advertisingCashReferencePattern),currency:z.literal("INR"),cash_amount_minor:z.string().regex(/^[1-9][0-9]{0,18}$/),gross_amount_minor:cashTotal,remaining_amount_minor:cashTotal,credit_count:z.number().int().min(2).max(50),finalized_at:time,confirmed_at:time,recorded_at:time}).refine(item=>item.id===item.change_id&&BigInt(item.gross_amount_minor)>=BigInt(item.cash_amount_minor)&&BigInt(item.remaining_amount_minor)<=BigInt(item.gross_amount_minor)&&BigInt(item.credit_count)<=BigInt(item.cash_amount_minor),"Split settlement accounting is inconsistent");
const splitCreditPage=z.object({configured:z.boolean(),items:z.array(splitCreditItem).max(50),next_before_change_id:advertisingCashChangeID.optional()});
export function getAdvertisingSplitCredits(before:string,signal?:AbortSignal){return requestJSON(`/admin/api/v1/advertising/split-credit-settlements${before?`?${new URLSearchParams({before_change_id:before}).toString()}`:""}`,splitCreditPage,{signal});}
const nettingLineID=z.string().regex(/^[a-f0-9]{64}$/);
const splitDebit=z.object({id:advertisingCashChangeID,change_id:advertisingCashChangeID,original_change_id:advertisingCashChangeID,original_credit_id:nettingLineID,kind:z.literal("SPLIT_CREDIT_DEBIT"),provider:z.string().regex(advertisingCashReferencePattern),currency:z.literal("INR"),amount_minor:z.string().regex(/^[1-9][0-9]{0,15}$/),finalized_at:time,settled_at:time,recorded_at:time}).refine(item=>item.id===item.change_id&&item.original_change_id!==item.change_id&&BigInt(item.amount_minor)<=9007199254740991n,"Physical debit identity or amount is inconsistent");
const splitDebitPage=z.object({configured:z.boolean(),items:z.array(splitDebit).max(50),next_before_change_id:advertisingCashChangeID.optional()});
export function getAdvertisingSplitDebits(original:string,before:string,signal?:AbortSignal){const query=new URLSearchParams({original_change_id:original});if(before)query.set("before_change_id",before);return requestJSON(`/admin/api/v1/advertising/split-credit-debits?${query.toString()}`,splitDebitPage,{signal});}
const splitBankCreditPage=z.object({items:z.array(z.object({id:nettingLineID,settlement_change_id:advertisingCashChangeID,currency:z.literal("INR"),amount_minor:z.string().regex(/^[1-9][0-9]{0,18}$/),settled_at:time})).max(50),next_before_id:nettingLineID.optional()});
export function getAdvertisingSplitBankCredits(settlement:string,before:string,signal?:AbortSignal){const query=new URLSearchParams({settlement_change_id:settlement});if(before)query.set("before_id",before);return requestJSON(`/admin/api/v1/advertising/split-bank-credits?${query.toString()}`,splitBankCreditPage,{signal});}
const nettingHistory=z.object({items:z.array(z.object({id:nettingLineID,netting_change_id:advertisingCashChangeID,original_change_id:advertisingCashChangeID,currency:z.string().regex(/^[A-Z]{3}$/),amount_minor:z.string().regex(/^[1-9][0-9]{0,18}$/),finalized_at:time,recorded_at:time,settlement_kind:z.enum(["CASH_NETTING","ZERO_CASH_SETTLEMENT","SPLIT_CREDIT_SETTLEMENT"]).optional()})).max(50),next_before_id:nettingLineID.optional()});
export type NettingDirection="INCOMING"|"OUTGOING";
export function getAdvertisingNettingHistory(receiptChangeID:string,direction:NettingDirection,beforeID:string,signal?:AbortSignal){
  const query=new URLSearchParams({receipt_change_id:receiptChangeID,direction});
  if(beforeID)query.set("before_id",beforeID);
  return requestJSON(`/admin/api/v1/advertising/cash-netting-history?${query.toString()}`,nettingHistory,{signal});
}
export type AdvertisingCashEntry=z.infer<typeof cashEntry>;
export type AdvertisingCashReceipt=z.infer<typeof cashReceipt>;
export type AdvertisingWorkspace=z.infer<typeof workspace>;
export type AdvertisingPolicy=z.infer<typeof policy>;
export type AdvertisingTerms=z.infer<typeof terms>;
export type AdvertisingReport=z.infer<typeof report>;
export function getAdvertising(signal?:AbortSignal){return requestJSON("/admin/api/v1/advertising",workspace,{signal});}
export function getAdvertisingCashReceipts(beforeChangeID:string,signal?:AbortSignal){
  const query=beforeChangeID?`?${new URLSearchParams({before_change_id:beforeChangeID}).toString()}`:"";
  return requestJSON(`/admin/api/v1/advertising/cash-receipts${query}`,cashReceipts,{signal});
}
export function getAdvertisingCashAdjustments(originalChangeID:string,beforeChangeID:string,signal?:AbortSignal){
  const query=new URLSearchParams({original_change_id:originalChangeID});
  if(beforeChangeID)query.set("before_change_id",beforeChangeID);
  return requestJSON(`/admin/api/v1/advertising/cash-adjustments?${query.toString()}`,cashAdjustments,{signal});
}
export function importAdvertising(input:{policy_id:string;expected_revision:number;start_date:string;end_date:string},csrf:string,key:string){return requestJSON("/admin/api/v1/advertising/reports/import",report,{method:"POST",headers:{"X-CSRF-Token":csrf,"Idempotency-Key":key},body:JSON.stringify(input)});}
export function advertisingScenario(input:Record<string,string>){return requestJSON(`/admin/api/v1/advertising/scenario?${new URLSearchParams(input).toString()}`,scenario);}
export function displayMicros(value:string,currency:string){const amount=BigInt(value),sign=amount<0n?"−":"",absolute=amount<0n?-amount:amount;return `${currency} ${sign}${(absolute/1_000_000n).toLocaleString()}.${(absolute%1_000_000n).toString().padStart(6,"0")}`;}
export function displayBasisPoints(value: string) {
  const points = BigInt(value);
  return `${(points / 100n).toLocaleString()}.${(points % 100n).toString().padStart(2, "0")}%`;
}
