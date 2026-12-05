import {afterEach,describe,expect,it,vi} from "vitest";
import {getPromotion,getPromotions} from "./promotions";

afterEach(()=>{vi.unstubAllGlobals();});
const id="10000000-0000-4000-8000-000000000001";
const terms={code:"LOCAL10",title:"Local essentials",currency:"INR",minimum_subtotal_minor:0,discount_basis_points:1000,maximum_discount_minor:0,starts_at:"2030-01-01T00:00:00Z",ends_at:"2030-02-01T00:00:00Z"};
const campaign={id,revision:2,draft_revision:1,draft_fingerprint:"a".repeat(64),draft:terms,published:{campaign_id:id,revision:2,draft_revision:1,fingerprint:"b".repeat(64),terms},updated_at:"2026-11-05T00:00:00Z"};
function reply(body:unknown){const fetcher=vi.fn(()=>Promise.resolve(Response.json(body)));vi.stubGlobal("fetch",fetcher);return fetcher;}
describe("promotion workspace contract",()=>{
  it("uses a bounded cursor page, same-origin credentials and cancellation signal",async()=>{
    const fetcher=reply({enabled:true,items:[campaign],next_cursor:id});const controller=new AbortController();const result=await getPromotions(id,controller.signal);expect(result.items[0]?.published?.terms.discount_basis_points).toBe(1000);expect(fetcher).toHaveBeenCalledWith(`/admin/api/v1/promotions?limit=50&after=${id}`,expect.objectContaining({credentials:"same-origin",signal:controller.signal}));
  });
  it.each([
    {...campaign,draft:{...terms,minimum_subtotal_minor:9007199254740992}},
    {...campaign,draft:{...terms,discount_basis_points:10001}},
    {...campaign,draft:{...terms,maximum_discount_minor:-1}},
    {...campaign,draft:{...terms,ends_at:terms.starts_at}},
    {...campaign,published:{...campaign.published,campaign_id:"20000000-0000-4000-8000-000000000001"}},
    {...campaign,published:{...campaign.published,draft_revision:2}},
    {...campaign,draft_fingerprint:"unverified"},
  ])("rejects invalid amount or mismatched authority without returning campaign data",async(record)=>{
    reply({enabled:true,items:[record]});await expect(getPromotions()).rejects.toMatchObject({code:"ADMIN_CONTRACT_INVALID"});
  });
  it("accepts the disabled empty workspace without inventing a campaign",async()=>{
    reply({enabled:false,items:[]});await expect(getPromotions()).resolves.toEqual({enabled:false,items:[]});
  });
  it("reads a saved campaign directly rather than inferring its revision from a page",async()=>{
    const fetcher=reply(campaign);await expect(getPromotion(id)).resolves.toMatchObject({id,draft_fingerprint:campaign.draft_fingerprint,revision:2});expect(fetcher).toHaveBeenCalledWith(`/admin/api/v1/promotions/${id}`,expect.objectContaining({credentials:"same-origin"}));
  });
});
