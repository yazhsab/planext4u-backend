import {z} from "zod";
import {requestJSON} from "./client";

const revision = z.number().int().positive();
const geography = z.object({id:z.uuid(),parent_id:z.uuid().optional(),country:z.string(),kind:z.enum(["HQ","COUNTRY","STATE","CITY"]),level:z.number().int().min(1).max(4),code:z.string(),name:z.string(),zone_code:z.string().optional(),postal_codes:z.array(z.string()),latitude_microdegrees:z.number().int().optional(),longitude_microdegrees:z.number().int().optional(),radius_meters:z.number().int().nonnegative(),revision,updated_at:z.string()});
const node = z.object({id:z.uuid(),parent_id:z.uuid().optional(),country:z.string(),level:z.number().int().min(1).max(12),role_code:z.string(),role_title:z.string(),geography_id:z.uuid(),name:z.string(),direction:z.string().optional(),division_number:z.number().int().optional(),revision,updated_at:z.string()});
const membership = z.object({id:z.uuid(),node_id:z.uuid(),identity_id:z.string(),is_primary:z.boolean(),valid_from:z.string(),valid_until:z.string().optional(),revision,updated_at:z.string(),active:z.boolean()});
const workspace = z.object({country:z.string(),geography:z.array(geography),reporting_nodes:z.array(node),members:z.array(membership),role_definitions:z.array(z.object({level:z.number().int(),code:z.string(),title:z.string(),directions:z.array(z.string()),division_numbers:z.array(z.number().int())})),has_more:z.boolean(),snapshot_at:z.string()});
export type OrganizationWorkspace = z.infer<typeof workspace>;
export function getOrganization(signal?:AbortSignal):Promise<OrganizationWorkspace> {return requestJSON("/admin/api/v1/organization",workspace,{signal});}

const policy = z.object({revision:z.number().int().nonnegative(),global_revision:z.number().int().nonnegative(),roles:z.array(z.string()),sections:z.array(z.string()),actions:z.array(z.string()),cells:z.array(z.object({role:z.string(),section:z.string(),action:z.string(),allowed:z.boolean()})),bindings:z.array(z.object({subject_id:z.string(),roles:z.array(z.string()),revision,updated_at:z.string()})),legacy_compatibility:z.string()});
export type AccessWorkspace = z.infer<typeof policy>;
export function getAccess(signal?:AbortSignal):Promise<AccessWorkspace> {return requestJSON("/admin/api/v1/access",policy,{signal});}
