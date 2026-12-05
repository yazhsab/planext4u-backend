import {z} from "zod";
import {requestJSON} from "./client";
const facility=z.object({id:z.uuid(),revision:z.number().int().positive(),kind:z.enum(["WAREHOUSE","MICRO_HUB"]),parent_id:z.uuid().optional(),parent_revision:z.number().int().positive().optional(),name:z.string(),city_id:z.uuid(),coordinates:z.object({latitude_microdegrees:z.number().int(),longitude_microdegrees:z.number().int()}),radius_meters:z.number().int().positive(),postal_codes:z.array(z.string()),rider_ids:z.array(z.uuid()),evidence_reference:z.string(),valid_until:z.string(),active:z.boolean()});
const facilities=z.object({items:z.array(facility),next_cursor:z.string().optional(),has_more:z.boolean()});
const stock=z.object({items:z.array(z.object({facility_id:z.uuid(),variant_id:z.string(),available_quantity:z.number().int().nonnegative(),revision:z.number().int().nonnegative(),reconciled:z.boolean()})),next_cursor:z.string().optional(),has_more:z.boolean()});
const ledger=z.object({items:z.array(z.object({id:z.number().int().positive(),facility_id:z.uuid(),variant_id:z.string(),delta:z.number().int(),kind:z.string(),change_id:z.string().optional(),reservation_id:z.string().optional(),reference:z.string(),created_at:z.string()})),next_cursor:z.number().int().positive().optional(),has_more:z.boolean()});
export type Facility=z.infer<typeof facility>;
function query(cursor:string|number):string {const params=new URLSearchParams({limit:"100"});if(cursor)params.set("cursor",String(cursor));return params.toString();}
export function getFacilities(cursor:string,signal?:AbortSignal):Promise<z.infer<typeof facilities>>{return requestJSON(`/admin/api/v1/organization/facilities?${query(cursor)}`,facilities,{signal});}
export function getFacilityStock(id:string,cursor:string,signal?:AbortSignal):Promise<z.infer<typeof stock>>{return requestJSON(`/admin/api/v1/organization/facilities/${encodeURIComponent(id)}/stock?${query(cursor)}`,stock,{signal});}
export function getFacilityLedger(id:string,cursor:number,signal?:AbortSignal):Promise<z.infer<typeof ledger>>{return requestJSON(`/admin/api/v1/organization/facilities/${encodeURIComponent(id)}/ledger?${query(cursor)}`,ledger,{signal});}
