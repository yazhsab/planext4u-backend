import {z} from "zod";
import {requestJSON} from "./client";
const coordinates=z.object({latitude_microdegrees:z.number().int(),longitude_microdegrees:z.number().int()});
const evidence={revision:z.number().int().positive(),city_id:z.uuid(),coordinates,evidence_reference:z.string(),valid_until:z.string(),active:z.boolean()};
const workspace=z.object({country:z.string(),vendor_reach:z.array(z.object({...evidence,vendor_id:z.uuid(),application_revision:z.number().int().positive(),tier:z.string(),state_ids:z.array(z.uuid())})),delivery_locations:z.array(z.object({...evidence,address_id:z.uuid(),customer_id:z.uuid(),address_revision:z.number().int().positive(),address_fingerprint:z.string()})),tiers:z.array(z.object({name:z.string(),minimum_basis_points:z.number().int(),maximum_basis_points:z.number().int(),radius_meters:z.number().int(),reach:z.string()})),has_more:z.boolean(),snapshot_at:z.string()});
const vendorSource=z.object({vendor_id:z.uuid(),application_revision:z.number().int().positive()});
const addressSource=z.object({address_id:z.uuid(),customer_id:z.uuid(),address_revision:z.number().int().positive(),postal_code:z.string(),locality:z.string()});
export type ServiceAreaWorkspace=z.infer<typeof workspace>;
export function getServiceAreas(signal?:AbortSignal):Promise<ServiceAreaWorkspace>{return requestJSON("/admin/api/v1/organization/commercial-geography",workspace,{signal});}
export function getVendorGeographicSource(id:string,signal?:AbortSignal):Promise<z.infer<typeof vendorSource>>{return requestJSON(`/admin/api/v1/organization/commercial-geography/vendors/${encodeURIComponent(id)}`,vendorSource,{signal});}
export function getAddressGeographicSource(id:string,signal?:AbortSignal):Promise<z.infer<typeof addressSource>>{return requestJSON(`/admin/api/v1/organization/commercial-geography/addresses/${encodeURIComponent(id)}`,addressSource,{signal});}
