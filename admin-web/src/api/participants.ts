import {z} from "zod";
import {requestJSON} from "./client";
const profile=z.object({identity_id:z.string(),roles:z.array(z.string()),primary_role:z.string(),status:z.enum(["ONLINE","REGISTERED","REJECTED"]),attributes:z.record(z.string(),z.string()),metrics:z.record(z.string(),z.number().int()),revision:z.number().int().positive(),joined_at:z.string(),enrolled_at:z.string(),status_changed_at:z.string(),updated_at:z.string(),operational_allowed:z.boolean()});
const workspace=z.object({country:z.string(),roles:z.array(z.string()),statuses:z.array(z.string()),items:z.array(profile),next_cursor:z.string().optional(),snapshot_at:z.string()});
const events=z.object({events:z.array(z.object({revision:z.number().int().positive(),status:z.enum(["ONLINE","REGISTERED","REJECTED"]),effective_at:z.string(),verification_reference:z.string().optional(),change_id:z.string()}))});
export type ParticipantWorkspace=z.infer<typeof workspace>;
export type ParticipantProfile=z.infer<typeof profile>;
export function getParticipants(cursor:string,signal?:AbortSignal):Promise<ParticipantWorkspace>{const params=new URLSearchParams({limit:"100"});if(cursor)params.set("cursor",cursor);return requestJSON(`/admin/api/v1/participants?${params.toString()}`,workspace,{signal});}
export function getParticipantHistory(id:string,signal?:AbortSignal):Promise<z.infer<typeof events>>{return requestJSON(`/admin/api/v1/participants/${encodeURIComponent(id)}/history`,events,{signal});}
