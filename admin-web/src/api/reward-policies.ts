import {z} from "zod";
import {requestJSON} from "./client";

const whole = z.number().int().nonnegative().max(Number.MAX_SAFE_INTEGER);
const registrationPolicy = z.object({
  id:z.uuid(), revision:whole, expected_revision:whole, version:z.string(), active:z.boolean(),
  eligible_created_from:z.iso.datetime({offset:true}), welcome_points:whole,
  referral_sender_points:whole, referral_recipient_points:whole,
  welcome_expiry_seconds:whole, referral_expiry_seconds:whole,
  welcome_device_account_limit:whole, require_distinct_referral_device:z.boolean(),
  change_id:z.string(), published_at:z.iso.datetime({offset:true}),
});
const registrationWorkspace = z.object({country:z.string(),configured:z.boolean(),policy:registrationPolicy.nullable().optional(),snapshot_at:z.iso.datetime({offset:true})});
const rule = z.object({id:z.uuid(),source_kind:z.enum(["POST","REEL","CREATOR"]),metric:z.enum(["QUALIFIED_VIEW","LIKE","COMMENT","SHARE","SUBSCRIBER_CONVERSION"]),unique_actor_threshold:whole,points:whole});
const creatorPolicy = z.object({id:z.uuid(),revision:whole,enabled:z.boolean(),subscriber_conversion:z.literal("ACCEPTED_FOLLOW").optional(),minimum_view_seconds:whole,view_session_ttl_seconds:whole,reward_expiry_seconds:whole,creator_daily_points_cap:whole,telemetry_retention_days:whole,rules:z.array(rule).max(16)});
const creatorWorkspace = z.object({country:z.string(),policies:z.array(creatorPolicy).max(1),pending_claims:whole,waiting_budget_claims:whole,applied_claims:whole,rejected_claims:whole});
export type RegistrationRewardPolicy = z.infer<typeof registrationPolicy>;
export type CreatorRewardPolicy = z.infer<typeof creatorPolicy>;
export type CreatorRule = z.infer<typeof rule>;
export function getRegistrationRewardPolicies(signal?:AbortSignal):Promise<z.infer<typeof registrationWorkspace>> {return requestJSON("/admin/api/v1/policies/registration-rewards",registrationWorkspace,{signal});}
export function getCreatorRewardPolicies(signal?:AbortSignal):Promise<z.infer<typeof creatorWorkspace>> {return requestJSON("/admin/api/v1/policies/social-rewards",creatorWorkspace,{signal});}
