import {z} from "zod";
import {requestJSON} from "./client";

const integer=z.number().int().refine(Number.isSafeInteger);
const metric=z.object({key:z.string(),min:integer.nonnegative().optional(),max:integer.nonnegative().optional()});
export const audienceRuleSchema=z.object({roles:z.array(z.string()).optional(),primary_role_only:z.boolean(),statuses:z.array(z.enum(["ONLINE","REGISTERED","REJECTED"])).optional(),geography_id:z.uuid().optional(),reporting_node_id:z.uuid().optional(),primary_organization_only:z.boolean(),attributes:z.record(z.string(),z.string()).optional(),metrics:z.array(metric).optional(),min_tenure_days:z.number().int().min(0).max(36500).optional(),max_tenure_days:z.number().int().min(0).max(36500).optional()});
const audience=z.object({id:z.uuid(),name:z.string(),kind:z.enum(["STATIC","DYNAMIC"]),enabled:z.boolean(),rule:audienceRuleSchema.optional(),schedule_seconds:z.number().int().min(0).max(86400),revision:integer.positive(),membership_revision:integer.nonnegative(),computed_revision:integer.nonnegative(),member_count:z.number().int().nonnegative(),last_computed_at:z.string().optional(),next_run_at:z.string().optional(),last_error_code:z.string().optional(),updated_at:z.string()});
const workspace=z.object({country:z.string(),items:z.array(audience),next_cursor:z.string().optional(),snapshot_at:z.string()});
const members=z.object({items:z.array(z.string()),next_cursor:z.string().optional(),membership_revision:integer.nonnegative(),computed_revision:integer.nonnegative()});
export type Audience=z.infer<typeof audience>;
export type AudienceRule=z.infer<typeof audienceRuleSchema>;
export type AudienceWorkspace=z.infer<typeof workspace>;
export type AudienceMemberPage=z.infer<typeof members>;
export function getAudiences(cursor:string,signal?:AbortSignal):Promise<AudienceWorkspace>{const query=new URLSearchParams({limit:"100"});if(cursor)query.set("cursor",cursor);return requestJSON(`/admin/api/v1/audiences?${query.toString()}`,workspace,{signal});}
export function getAudienceMembers(id:string,cursor:string,signal?:AbortSignal):Promise<AudienceMemberPage>{const query=new URLSearchParams({limit:"100"});if(cursor)query.set("cursor",cursor);return requestJSON(`/admin/api/v1/audiences/${encodeURIComponent(id)}/members?${query.toString()}`,members,{signal});}
