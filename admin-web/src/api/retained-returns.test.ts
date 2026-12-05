import {afterEach,describe,expect,it,vi} from "vitest";
import {getRetainedReturnPreview,getRetainedReturns} from "./retained-returns";

const id="10000000-0000-4000-8000-000000000001";
const source={source_id:id,currency:"INR",original_revenue_minor:20000,returned_minor:10000,retained_revenue_minor:10000,return_count:1,return_fingerprint:"a".repeat(64),cost_revision:1,authority_revision:0,authority_active:false};
afterEach(()=>{vi.restoreAllMocks();vi.unstubAllGlobals();});
describe("retained return wire authority",()=>{
 it("binds a read to its exact source and sends no scope selector",async()=>{const fetch=vi.fn((path:unknown)=>{expect(typeof path).toBe("string");return Promise.resolve(Response.json(source));});vi.stubGlobal("fetch",fetch);expect(await getRetainedReturnPreview(id)).toEqual(source);expect(fetch.mock.calls[0]?.[0]).toBe(`/admin/api/v1/franchise/retained-returns/${id}/preview`);});
 it.each([{...source,source_id:"10000000-0000-4000-8000-000000000002"},{...source,retained_revenue_minor:10001},{...source,currency:"USD"},{...source,return_fingerprint:"wrong"},{...source,authority_active:true},{...source,original_authority:{payment_id:"private"}}])("rejects inconsistent or widened source facts",async body=>{vi.stubGlobal("fetch",vi.fn(()=>Promise.resolve(Response.json(body))));await expect(getRetainedReturnPreview(id)).rejects.toThrow();});
 it("rejects malformed IDs before reading the server",async()=>{const fetch=vi.fn();vi.stubGlobal("fetch",fetch);await expect(getRetainedReturnPreview("invalid")).rejects.toThrow();expect(fetch).not.toHaveBeenCalled();});
 it.each([{enabled:true,jobs:[{authority_id:id,source_id:id,state:"APPLIED",attempts:1}]},{enabled:true,jobs:[{authority_id:id,source_id:id,state:"PENDING",attempts:1,applied_at:"2026-11-05T00:00:00Z"}]},{enabled:true,jobs:[{authority_id:id,source_id:id,state:"PAID",attempts:1}]},{enabled:true,jobs:[{authority_id:id,source_id:id,state:"PENDING",attempts:1},{authority_id:id,source_id:id,state:"PENDING",attempts:1}]}])("rejects unsupported, inconsistent or duplicated processing outcomes",async body=>{vi.stubGlobal("fetch",vi.fn(()=>Promise.resolve(Response.json(body))));await expect(getRetainedReturns()).rejects.toThrow();});
});
