import {z} from "zod";
import {requestJSON} from "./client";
const area=z.object({id:z.uuid(),kind:z.enum(["DISTRICT","NEIGHBORHOOD"]),parent_id:z.uuid(),code:z.string(),name:z.string(),active:z.boolean(),revision:z.number().int().positive(),updated_at:z.string()});
const areas=z.object({items:z.array(area),next_cursor:z.string().optional()});
const option=z.object({id:z.string(),kind:z.enum(["NATIONAL","ZONE","STATE","DISTRICT","CITY","NEIGHBORHOOD"]),name:z.string(),parent_id:z.string().optional(),zone_code:z.string().optional(),revision:z.number().int().positive()});
const options=z.object({items:z.array(option),next_cursor:z.string().optional()});
const location=z.object({city_id:z.uuid(),city_name:z.string(),city_revision:z.number().int().positive(),state_id:z.uuid(),state_name:z.string(),state_revision:z.number().int().positive(),country_id:z.uuid(),country_name:z.string(),zone_code:z.string().optional(),district_id:z.uuid().optional(),district_active:z.boolean(),district_name:z.string().optional(),district_revision:z.number().int().positive().optional(),assignment_revision:z.number().int().positive().optional()});
export type ClassifiedArea=z.infer<typeof area>;
export type ClassifiedAreaPage=z.infer<typeof areas>;
export type ClassifiedAreaKind=z.infer<typeof option>["kind"];
export function getClassifiedAreas(cursor:string,signal?:AbortSignal){const q=new URLSearchParams({limit:"100"});if(cursor)q.set("cursor",cursor);return requestJSON(`/admin/api/v1/classified-geography/areas?${q.toString()}`,areas,{signal});}
export function getClassifiedGeographyOptions(kind:ClassifiedAreaKind,parent:string,cursor:string,signal?:AbortSignal){const q=new URLSearchParams({kind,limit:"100"});if(parent)q.set("parent_id",parent);if(cursor)q.set("cursor",cursor);return requestJSON(`/admin/api/v1/classified-geography/options?${q.toString()}`,options,{signal});}
export function getClassifiedCityLocation(id:string,signal?:AbortSignal){return requestJSON(`/admin/api/v1/classified-geography/cities/${encodeURIComponent(id)}`,location,{signal});}
