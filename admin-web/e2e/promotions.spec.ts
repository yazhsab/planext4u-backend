import AxeBuilder from "@axe-core/playwright";
import {expect, test, type Page} from "@playwright/test";

import type {AdminOperationChange, AdminOperationInput, AdminSession} from "../src/api/client";
import type {PromotionCampaign, PromotionTerms} from "../src/api/promotions";
import {adminSession} from "../src/test/fixtures";

const liveID="10000000-0000-4000-8000-000000000001";
const draftID="10000000-0000-4000-8000-000000000002";
const now="2026-11-05T10:00:00Z";
const terms=(code:string,currency:"INR"|"NGN"="INR"):PromotionTerms=>({code,title:`${code} reviewed offer`,currency,minimum_subtotal_minor:10001,discount_basis_points:1234,maximum_discount_minor:1299,starts_at:"2026-12-01T03:45:00.123Z",ends_at:"2026-12-15T18:29:00.456Z"});
function campaigns(country:string):PromotionCampaign[] {
  const currency=country==="NG"?"NGN":"INR";
  const approved=terms(country==="NG"?"LAGOS10":"CHENNAI10",currency);
  approved.discount_basis_points=1000;
  return [{id:liveID,revision:2,draft_revision:1,draft_fingerprint:"a".repeat(64),draft:approved,published:{campaign_id:liveID,revision:2,draft_revision:1,fingerprint:"c".repeat(64),terms:approved},updated_at:now},
    {id:draftID,revision:4,draft_revision:3,draft_fingerprint:"b".repeat(64),draft:terms(country==="NG"?"LAGOSNEW":"CHENNAINEW",currency),updated_at:now}];
}
type FixtureOptions={mode?:"enabled"|"off"|"legacy";permissions?:boolean;mfa?:boolean;fresh?:boolean;access?:boolean;createdOutsidePage?:boolean};
async function fixture(page:Page,options:FixtureOptions={}) {
  let country="IN",items=campaigns(country);
  const requests:AdminOperationInput[]=[],reads:string[]=[],detailReads:string[]=[],unexpected:string[]=[];
  const records=new Map(items.map(item=>[`${adminSession.subject_id}:IN:${item.id}`,item]));
  const session=():AdminSession=>({...adminSession,roles:["PROMOTION_MANAGER"],allowed_countries:["IN","NG"],selected_country:country,
    capabilities:options.access===false?["admin.shell.read"]:["admin.shell.read","admin.campaign.manage","admin.operations.read"],
    assurance:{...adminSession.assurance,mfa_satisfied:options.mfa!==false,fresh_auth:options.fresh!==false},
    permissions:["READ","CREATE","UPDATE","PUBLISH","DELETE"].map(action=>({section:"COMMUNICATIONS",action,allowed:action==="READ"||options.permissions!==false})),
    navigation:[{id:"workspace",label:"Workspace",path:"/",capability:"admin.shell.read"},{id:"promotions",label:"Campaigns",path:"/promotions",capability:"admin.campaign.manage"},{id:"operations",label:"Operations",path:"/operations",capability:"admin.operations.read"}]});
  await page.route("**/admin/api/**",async route=>{
    const request=route.request(),url=new URL(request.url());
    const send=(body:unknown,status=200)=>route.fulfill({status,contentType:"application/json",body:JSON.stringify(body)});
    if(url.pathname==="/admin/api/v1/session")return send(session());
    if(url.pathname==="/admin/api/v1/session/country") {
      const body=request.postDataJSON()as{country:string};
      expect(["IN","NG"]).toContain(body.country);
      expect(request.headers()["x-csrf-token"]).toBe(adminSession.csrf_token);
      country=body.country;items=campaigns(country);
      for(const item of items)records.set(`${session().subject_id}:${country}:${item.id}`,item);
      return route.fulfill({status:204});
    }
    if(url.pathname==="/admin/api/v1/promotions") {
      reads.push(url.search);
      expect(request.method()).toBe("GET");
      expect([...url.searchParams.keys()]).toEqual(["limit"]);
      expect(url.searchParams.get("limit")).toBe("50");
      if(options.mode==="legacy")return send({error:{code:"NOT_FOUND",message:"Governed campaigns not installed",correlation_id:"synthetic-legacy",retryable:false}},404);
      return send({enabled:options.mode!=="off",items:options.mode==="off"?[]:items});
    }
    if(url.pathname==="/admin/api/v1/promotions/vendor-boost-rates") {
      expect(request.method()).toBe("GET");
      expect(url.search).toBe("");
      return send({enabled:false,country,head:null});
    }
    if(url.pathname.startsWith("/admin/api/v1/promotions/")) {
      expect(request.method()).toBe("GET");
      expect([...url.searchParams.keys()]).toEqual([]);
      const id=decodeURIComponent(url.pathname.slice("/admin/api/v1/promotions/".length));
      detailReads.push(id);
      const item=records.get(`${session().subject_id}:${country}:${id}`);
      if(options.access===false||options.mode==="off"||options.mode==="legacy"||!item)return send({error:{code:"NOT_FOUND",message:"Campaign not available in this session scope",correlation_id:"synthetic-detail-scope",retryable:false}},404);
      return send(item);
    }
    if(url.pathname==="/admin/api/v1/operations"&&request.method()==="POST") {
      expect(request.headers()["x-csrf-token"]).toBe(adminSession.csrf_token);
      const input=request.postDataJSON()as AdminOperationInput;
      requests.push(input);
      if(input.action==="UPSERT") {
        const payload=input.payload as{expected_revision:number;terms:PromotionTerms};
        const saved={id:input.target_id,revision:options.createdOutsidePage?7:1,draft_revision:options.createdOutsidePage?6:1,draft_fingerprint:(options.createdOutsidePage?"e":"d").repeat(64),draft:payload.terms,updated_at:now};
        records.set(`${session().subject_id}:${country}:${input.target_id}`,saved);
        if(!options.createdOutsidePage)items=[...items,saved];
      }
      return send({id:`synthetic-operation-${String(requests.length)}`,revision:1,tenant_id:"synthetic-tenant",country,
        command:{...input,correlation_id:"synthetic-browser-review"},risk:input.action==="UPSERT"?"STANDARD":"HIGH",status:input.action==="UPSERT"?"EXECUTED":"PENDING_APPROVAL",requested_by:adminSession.subject_id,created_at:now,updated_at:now},201);
    }
    unexpected.push(`${request.method()} ${url.pathname}`);
    return send({error:{code:"NOT_FOUND",message:"No fixture for this operation",correlation_id:"synthetic-unexpected",retryable:false}},404);
  });
  return {requests,reads,detailReads,unexpected};
}
async function layoutAndAccessibility(page:Page) {
  const results=await new AxeBuilder({page}).analyze();
  expect(results.violations.filter(v=>["serious","critical"].includes(v.impact??""))).toEqual([]);
  expect(await page.evaluate(()=>document.documentElement.scrollWidth>window.innerWidth)).toBe(false);
}
test.use({timezoneId:"Asia/Kolkata"});

test("scoped approved terms and drafts remain distinct with accessible responsive layout",async({page},testInfo)=>{
  const f=await fixture(page);
  await page.goto("/promotions");
  await expect(page.getByRole("heading",{name:"Offers with clear terms."})).toBeVisible();
  const live=page.getByRole("article").filter({has:page.getByRole("heading",{name:"CHENNAI10 reviewed offer"})});
  await expect(live.getByText("Published revision",{exact:true})).toBeVisible();
  await expect(live.getByText("Approved checkout terms · revision 2")).toBeVisible();
  await expect(live.getByText("10.00% off",{exact:false})).toBeVisible();
  await expect(live.getByText("₹100.01",{exact:true})).toBeVisible();
  await expect(live.getByText("₹12.99",{exact:true})).toBeVisible();
  await expect(live.getByText("The working draft has changes awaiting publication.")).toHaveCount(0);
  await expect(page.getByRole("article").filter({has:page.getByRole("heading",{name:"CHENNAINEW reviewed offer"})}).getByText("Draft only",{exact:true})).toBeVisible();
  await layoutAndAccessibility(page);
  await page.evaluate(()=>{if(document.activeElement instanceof HTMLElement)document.activeElement.blur();window.scrollTo(0,0);});
  await page.screenshot({path:testInfo.outputPath("promotions-library.png"),fullPage:true});
  await page.getByRole("combobox",{name:"Country context"}).selectOption("NG");
  await expect(page.getByText("Campaigns · NG",{exact:true})).toBeVisible();
  await expect(page.getByRole("heading",{name:"LAGOS10 reviewed offer"})).toBeVisible();
  await expect(page.getByRole("heading",{name:"CHENNAI10 reviewed offer"})).toHaveCount(0);
  await expect(page.getByRole("article").filter({has:page.getByRole("heading",{name:"LAGOS10 reviewed offer"})}).getByText(/NGN\s*100\.01/)).toBeVisible();
  expect(f.requests).toEqual([]);expect(f.unexpected).toEqual([]);
});

test("a fresh draft requires explicit terms and saves exact minor units without publication",async({page},testInfo)=>{
  const f=await fixture(page);
  await page.goto("/promotions");
  await page.getByRole("button",{name:"New campaign",exact:true}).click();
  const form=page.getByRole("form",{name:"Save campaign draft"});
  for(const label of ["Campaign title","Promotion code","Discount percentage","Purchase minimum (INR)","Maximum discount (INR)","Starts at","Ends at","Change reason"])await expect(form.getByLabel(label,{exact:true})).toHaveValue("");
  await form.getByLabel("Campaign title",{exact:true}).fill("Seasonal welcome");
  await form.getByLabel("Promotion code",{exact:true}).fill("welcome_25");
  await form.getByLabel("Discount percentage",{exact:true}).fill("12.34");
  await form.getByLabel("Purchase minimum (INR)",{exact:true}).fill("100.01");
  await form.getByLabel("Maximum discount (INR)",{exact:true}).fill("12.99");
  await form.getByLabel("Starts at",{exact:true}).fill("2026-12-01T09:15:00.123");
  await form.getByLabel("Ends at",{exact:true}).fill("2026-12-15T23:59:00.456");
  await form.getByLabel("Change reason",{exact:true}).fill("Explicit synthetic campaign review");
  await layoutAndAccessibility(page);
  await page.evaluate(()=>{if(document.activeElement instanceof HTMLElement)document.activeElement.blur();window.scrollTo(0,0);});
  await page.screenshot({path:testInfo.outputPath("promotions-explicit-draft.png"),fullPage:true});
  await form.getByRole("button",{name:"Save draft",exact:true}).click();
  await expect(page.getByText("Campaign draft saved",{exact:true})).toBeVisible();
  await expect.poll(()=>f.requests.length).toBe(1);
  expect(f.requests[0]).toMatchObject({domain:"CAMPAIGN",action:"UPSERT",payload:{expected_revision:0,terms:{code:"WELCOME_25",title:"Seasonal welcome",currency:"INR",minimum_subtotal_minor:10001,maximum_discount_minor:1299,discount_basis_points:1234,starts_at:"2026-12-01T03:45:00.123Z",ends_at:"2026-12-15T18:29:00.456Z"}}});
  const created=page.getByRole("article").filter({has:page.getByRole("heading",{name:"Seasonal welcome"})});
  await expect(created.getByText("Draft only",{exact:true})).toBeVisible();
  await expect(created.getByText("Published revision",{exact:true})).toHaveCount(0);
  expect(f.unexpected).toEqual([]);
});

test("publication requests bind the saved revision and fingerprint and remain pending independent approval",async({page})=>{
  const f=await fixture(page);
  await page.goto("/promotions");
  await page.getByRole("button",{name:"Review campaign CHENNAINEW",exact:true}).click();
  await page.getByRole("form",{name:"Save campaign draft"}).getByLabel("Discount percentage",{exact:true}).fill("99.99");
  const form=page.getByRole("form",{name:"Request campaign publication"});
  await form.getByLabel("Change reason",{exact:true}).fill("Independent review of exact saved terms");
  await form.getByRole("button",{name:"Request publication",exact:true}).click();
  await expect(page.getByText("Approval requested",{exact:true})).toBeVisible();
  await expect.poll(()=>f.requests.length).toBe(1);
  expect(f.requests[0]).toMatchObject({domain:"CAMPAIGN",action:"ACTIVATE",target_id:draftID,payload:{expected_revision:4,expected_draft_revision:3,draft_fingerprint:"b".repeat(64)}});
  const draft=page.getByRole("article").filter({has:page.getByRole("heading",{name:"CHENNAINEW reviewed offer"})});
  await expect(draft.getByText("Draft only",{exact:true})).toBeVisible();
  await expect(draft.getByText("Published revision",{exact:true})).toHaveCount(0);
  await expect(page.getByRole("link",{name:"View privileged operations"})).toHaveAttribute("href","/operations");
  expect(f.requests).toHaveLength(1);expect(f.unexpected).toEqual([]);
});

for(const mode of ["permissions","mfa","fresh"]as const)test(`${mode} restrictions prevent draft or publication effects`,async({page})=>{
  const f=await fixture(page,{[mode]:false});
  await page.goto("/promotions");
  await page.getByRole("button",{name:"Review campaign CHENNAINEW",exact:true}).click();
  await expect(page.getByRole("form",{name:"Save campaign draft"}).getByRole("button",{name:"Save draft",exact:true})).toBeDisabled();
  await expect(page.getByRole("form",{name:"Request campaign publication"}).getByRole("button",{name:"Request publication",exact:true})).toBeDisabled();
  if(mode!=="permissions")await expect(page.getByRole("link",{name:"Refresh MFA to request this change"})).toHaveCount(2);
  else await expect(page.getByText("Your permissions allow viewing this campaign.")).toHaveCount(2);
  expect(f.requests).toEqual([]);expect(f.unexpected).toEqual([]);
});

for(const mode of ["off","legacy"]as const)test(`${mode} publishing preserves an explicit non-writing operations fallback`,async({page})=>{
  const f=await fixture(page,{mode});
  await page.goto("/promotions");
  await expect(page.getByRole("heading",{name:"Campaign publication is off",exact:true})).toBeVisible();
  await expect(page.getByRole("button",{name:"New campaign",exact:true})).toBeDisabled();
  await expect(page.getByRole("form")).toHaveCount(0);
  await expect(page.getByRole("link",{name:"Open privileged operations"})).toHaveAttribute("href","/operations");
  await layoutAndAccessibility(page);
  expect(f.requests).toEqual([]);expect(f.unexpected).toEqual([]);
});

test("restricted campaign access does not request campaign records",async({page})=>{
  const f=await fixture(page,{access:false});
  await page.goto("/promotions");
  await expect(page.getByRole("heading",{name:"Campaign access restricted",exact:true})).toBeVisible();
  expect(f.reads).toEqual([]);expect(f.requests).toEqual([]);expect(f.unexpected).toEqual([]);
});

test("a saved draft outside the current list page uses authoritative detail for publication",async({page})=>{
  const f=await fixture(page,{createdOutsidePage:true});
  await page.goto("/promotions");
  await page.getByRole("button",{name:"New campaign",exact:true}).click();
  const draft=page.getByRole("form",{name:"Save campaign draft"});
  await draft.getByLabel("Campaign title",{exact:true}).fill("Saved beyond current page");
  await draft.getByLabel("Promotion code",{exact:true}).fill("OUTSIDE50");
  await draft.getByLabel("Discount percentage",{exact:true}).fill("7.89");
  await draft.getByLabel("Purchase minimum (INR)",{exact:true}).fill("100.01");
  await draft.getByLabel("Maximum discount (INR)",{exact:true}).fill("0");
  await draft.getByLabel("Starts at",{exact:true}).fill("2026-12-01T09:15:00.123");
  await draft.getByLabel("Ends at",{exact:true}).fill("2026-12-15T23:59:00.456");
  await draft.getByLabel("Change reason",{exact:true}).fill("Save exact synthetic draft outside this page");
  await draft.getByRole("button",{name:"Save draft",exact:true}).click();
  await expect(page.getByText("Campaign draft saved",{exact:true})).toBeVisible();
  await expect.poll(()=>f.requests.length).toBe(1);
  const savedID=f.requests[0]?.target_id;
  expect(savedID).toBeTruthy();
  await expect.poll(()=>f.detailReads.includes(savedID??"")).toBe(true);
  await expect(page.getByRole("article").filter({has:page.getByRole("heading",{name:"Saved beyond current page"})})).toHaveCount(0);
  await expect(page.getByRole("heading",{name:"Review & edit campaign",exact:true})).toBeVisible();
  const publication=page.getByRole("form",{name:"Request campaign publication"});
  await expect(publication).toBeVisible();
  await publication.getByLabel("Change reason",{exact:true}).fill("Independently review actual detail revision");
  await publication.getByRole("button",{name:"Request publication",exact:true}).click();
  await expect(page.getByText("Approval requested",{exact:true})).toBeVisible();
  expect(f.requests[1]).toMatchObject({domain:"CAMPAIGN",action:"ACTIVATE",target_id:savedID,payload:{expected_revision:7,expected_draft_revision:6,draft_fingerprint:"e".repeat(64)}});
  expect(f.unexpected).toEqual([]);
});

test("disabled Boost publication leaves the existing campaigns workspace available",async({page})=>{
  const f=await fixture(page);
  await page.goto("/promotions");
  const boost=page.getByRole("region",{name:"Vendor Boost rates"});
  await expect(boost.getByText("Boost rate publication is off for this workspace.")).toBeVisible();
  await expect(boost.getByRole("form")).toHaveCount(0);
  await expect(page.getByRole("heading",{name:"CHENNAI10 reviewed offer"})).toBeVisible();
  await layoutAndAccessibility(page);
  expect(f.requests).toEqual([]);
  expect(f.unexpected).toEqual([]);
});

test("Boost publication retries the exact request and requires a different administrator",async({page})=>{
  const path="/admin/api/v1/promotions/vendor-boost-rates";
  const operations="/admin/api/v1/operations";
  const scope={placement_code:"HOME_BANNER",duration_seconds:3600};
  const requester=adminSession.subject_id;
  const approver="other-boost-admin";
  const changeID="change-"+"d".repeat(64);
  const digest="b".repeat(64);
  let actor=requester;
  let change:AdminOperationChange|undefined;
  let decisionCount=0;
  const submissions:{correlation:string;input:AdminOperationInput}[]=[];
  const unexpected:string[]=[];
  const priorHead={id:liveID,revision:1,state:"PAUSED",currency:"INR",
    effective_at:"2026-11-01T00:00:00Z",evidence_sha256:"a".repeat(64)};
  await page.clock.setFixedTime(new Date(now));
  await page.route("**/admin/api/**",async route=>{
    const request=route.request();
    const url=new URL(request.url());
    const send=(body:unknown,status=200)=>route.fulfill({status,contentType:"application/json",body:JSON.stringify(body)});
    if(url.pathname==="/admin/api/v1/session") return send({...adminSession,subject_id:actor,
      roles:["PROMOTION_MANAGER"],selected_country:"IN",capabilities:["admin.shell.read","admin.campaign.manage","admin.operations.read"],
      assurance:{...adminSession.assurance,mfa_satisfied:true,fresh_auth:true},
      permissions:["READ","PUBLISH"].map(action=>({section:"COMMUNICATIONS",action,allowed:true})),
      navigation:[{id:"workspace",label:"Workspace",path:"/",capability:"admin.shell.read"},
        {id:"promotions",label:"Campaigns",path:"/promotions",capability:"admin.campaign.manage"},
        {id:"operations",label:"Operations",path:"/operations",capability:"admin.operations.read"}]});
    if(url.pathname==="/admin/api/v1/promotions") return send({enabled:true,items:[]});
    if(url.pathname===path) {
      expect(request.method()).toBe("GET");
      if(!url.search) return send({enabled:true,country:"IN",head:null});
      expect(Object.fromEntries(url.searchParams)).toEqual({placement_code:scope.placement_code,duration_seconds:"3600"});
      return send({enabled:true,country:"IN",...scope,head:priorHead});
    }
    if(url.pathname===operations&&request.method()==="GET") return send({changes:change?[change]:[]});
    if(url.pathname===operations&&request.method()==="POST") {
      expect(actor).toBe(requester);
      expect(request.headers()["x-csrf-token"]).toBe(adminSession.csrf_token);
      const correlation=request.headers()["x-correlation-id"]??"";
      expect(correlation).toMatch(/^[a-f0-9-]{36}$/);
      const input=request.postDataJSON() as AdminOperationInput;
      submissions.push({correlation,input});
      change={id:changeID,revision:1,tenant_id:"synthetic-tenant",country:"IN",
        command:{...input,correlation_id:correlation},risk:"HIGH",status:"PENDING_APPROVAL",
        requested_by:requester,created_at:now,updated_at:now};
      if(submissions.length===1) return send({error:{code:"FIXTURE_LOST_ACK",
        message:"The result could not be confirmed.",correlation_id:correlation,retryable:true}},503);
      return send(change,201);
    }
    if(url.pathname===`${operations}/${changeID}/approve`&&request.method()==="POST"&&change) {
      expect(actor).toBe(approver);
      expect(request.headers()["x-csrf-token"]).toBe(adminSession.csrf_token);
      expect(request.postDataJSON()).toEqual({expected_revision:1});
      decisionCount++;
      change={...change,revision:2,status:"EXECUTED",approved_by:approver};
      return send(change);
    }
    unexpected.push(`${request.method()} ${url.pathname}`);
    return send({error:{code:"NOT_FOUND",message:"No synthetic fixture",correlation_id:"synthetic-boost",retryable:false}},404);
  });

  await page.goto("/promotions");
  const lookup=page.getByRole("form",{name:"Find an approved Boost rate"});
  await lookup.getByLabel("Placement code").fill(scope.placement_code);
  await lookup.getByLabel("Duration in seconds").fill("3600");
  await lookup.getByRole("button",{name:"Check approved rate"}).click();
  await expect(page.getByRole("heading",{name:"Latest approved rate"})).toBeVisible();
  const form=page.getByRole("form",{name:"Request vendor Boost rate publication"});
  await expect(form.getByText(/Expected revision 1/)).toBeVisible();
  await form.getByLabel("Rate availability").selectOption("AVAILABLE");
  await form.getByLabel("Effective from (UTC)").fill("2026-11-06T10:00");
  await form.getByLabel("Expires at (UTC)").fill("2026-11-10T10:00");
  await form.getByLabel("Price (INR)").fill("129.95");
  await form.getByLabel("Evidence SHA-256").fill(digest);
  await form.getByLabel("Verified reason").fill("Verified synthetic placement terms");
  await layoutAndAccessibility(page);
  await form.getByRole("button",{name:"Request Boost rate approval"}).click();
  await form.getByRole("button",{name:"Retry the exact rate request"}).click();
  await expect(form.getByText("Boost rate approval requested.")).toBeVisible();
  expect(submissions).toHaveLength(2);
  expect(submissions[0]).toEqual(submissions[1]);
  expect(submissions[0]?.input.target_id).toMatch(/^[a-f0-9-]{36}$/);
  expect(submissions[0]?.input).toMatchObject({domain:"CAMPAIGN",action:"PUBLISH_VENDOR_BOOST_RATE",
    reason:"Verified synthetic placement terms",
    payload:{...scope,expected_revision:1,state:"AVAILABLE",currency:"INR",price_minor:12995,
      effective_at:"2026-11-06T10:00:00.000Z",expires_at:"2026-11-10T10:00:00.000Z",evidence_sha256:digest}});

  await form.getByRole("link",{name:"Open the change register"}).click();
  await page.getByText("Review Boost rate",{exact:true}).click();
  await expect(page.getByText("Awaiting another administrator.")).toBeVisible();
  await expect(page.getByRole("button",{name:"Approve Boost rate"})).toHaveCount(0);
  expect(decisionCount).toBe(0);

  actor=approver;
  await page.reload();
  await page.getByText("Review Boost rate",{exact:true}).click();
  await expect(page.getByText("₹129.95",{exact:true})).toBeVisible();
  await expect(page.getByText(digest,{exact:true})).toBeVisible();
  const approve=page.getByRole("button",{name:"Approve Boost rate"});
  await expect(approve).toBeEnabled();
  await approve.click();
  await expect(page.getByText("View Boost rate terms",{exact:true})).toBeVisible();
  expect(decisionCount).toBe(1);
  expect(unexpected).toEqual([]);
  await layoutAndAccessibility(page);
});
