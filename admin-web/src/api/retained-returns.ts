import {z} from "zod";
import type {components} from "./schema.gen";
import {requestJSON} from "./client";

export type RetainedReturnPreview=components["schemas"]["RetainedReturnPreview"];
export type RetainedReturnJob=components["schemas"]["RetainedReturnJob"];
export type RetainedReturnWorkspace=components["schemas"]["RetainedReturnWorkspace"];
export type RetainedCostApproval=components["schemas"]["RetainedCostApproval"];

const minor=z.number().int().nonnegative().max(Number.MAX_SAFE_INTEGER);
const revision=z.number().int().nonnegative().max(Number.MAX_SAFE_INTEGER);
const preview:z.ZodType<RetainedReturnPreview>=z.strictObject({source_id:z.uuid(),currency:z.enum(["INR","NGN"]),original_revenue_minor:minor,returned_minor:minor,retained_revenue_minor:minor,return_count:z.number().int().min(1).max(1000),return_fingerprint:z.string().regex(/^[a-f0-9]{64}$/),cost_revision:revision.refine(v=>v>0),authority_revision:revision,authority_active:z.boolean()}).refine(v=>BigInt(v.returned_minor)+BigInt(v.retained_revenue_minor)===BigInt(v.original_revenue_minor)&&(!v.authority_active||v.authority_revision>0),"The verified source amounts or revisions are inconsistent.");
const job:z.ZodType<RetainedReturnJob>=z.strictObject({authority_id:z.uuid(),source_id:z.uuid(),state:z.enum(["PENDING","APPLIED","SUPERSEDED","REQUIRES_REVIEW"]),attempts:z.number().int().nonnegative().max(2147483647),last_error:z.string().max(160).optional(),previous_batch_id:z.uuid().optional(),replacement_batch_id:z.uuid().optional(),applied_at:z.iso.datetime({offset:true}).optional()}).refine(v=>(v.state==="APPLIED")===Boolean(v.applied_at),"The accounting result is incomplete.");
const workspace:z.ZodType<RetainedReturnWorkspace>=z.strictObject({enabled:z.boolean(),jobs:z.array(job).max(100)}).refine(v=>new Set(v.jobs.map(j=>j.authority_id)).size===v.jobs.length,"Duplicate processing records were returned.");

export function getRetainedReturns(signal?:AbortSignal):Promise<RetainedReturnWorkspace>{return requestJSON("/admin/api/v1/franchise/retained-returns",workspace,{signal});}
export async function getRetainedReturnPreview(sourceID:string,signal?:AbortSignal):Promise<RetainedReturnPreview>{
 const id=z.uuid().parse(sourceID).toLowerCase();
 const result=await requestJSON(`/admin/api/v1/franchise/retained-returns/${encodeURIComponent(id)}/preview`,preview,{signal});
 if(result.source_id!==id)throw new Error("The service returned a different source. Refresh before continuing.");
 return result;
}
