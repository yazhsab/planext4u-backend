import AxeBuilder from "@axe-core/playwright";
import {expect,test} from "@playwright/test";
import {adminSession,operationPage} from "../src/test/fixtures";
import type {AdminOperationInput} from "../src/api/client";

test("reviews geographic sources and recovers the original allocation proposal",async({page},info)=>{
 const original=`change-${"a".repeat(64)}`,allocation=`change-${"b".repeat(64)}`,source="1d9fe837-fc0d-4c96-99dc-8980015de170";
 const requests:{body:string;correlation:string}[]=[];let lose=true;
 await page.route("**/admin/api/v1/**",async route=>{
  const req=route.request(),url=new URL(req.url());let body:unknown;
  if(url.pathname==="/admin/api/v1/session")body=adminSession;
  else if(url.pathname==="/admin/api/v1/advertising")body={provider_configured:false,diagnostics_configured:false,report_state:"UNCONFIGURED",policies_truncated:false,reports_truncated:false,imports_truncated:false,diagnostics_truncated:false,policies:[],reports:[],imports:[],diagnostics:[],reports_basis:"GOOGLE_REPORTED_ESTIMATE",recognized_revenue:false};
  else if(url.pathname==="/admin/api/v1/advertising/split-credit-settlements")body={configured:false,items:[]};
  else if(url.pathname==="/admin/api/v1/advertising/zero-cash-settlements")body={configured:false,items:[]};
  else if(url.pathname==="/admin/api/v1/advertising/cash-receipts")body={configured:false,adjustments_configured:false,items:[{id:original,change_id:original,provider:"ADMOB",currency:"INR",amount_minor:"100000",adjusted_amount_minor:"0",net_amount_minor:"100000",finalized_at:"2026-11-03T00:00:00Z",settled_at:"2026-11-04T00:00:00Z",recorded_at:"2026-11-05T00:00:00Z"}]};
  else if(url.pathname==="/admin/api/v1/advertising/geographic-allocations")body={configured:true,status:{original_change_id:original,revision:1,change_id:allocation,currency:"INR",original_minor:"100000",net_minor:"100000",cash_current:true,line_count:1},items:[{change_id:allocation,revision:1,currency:"INR",net_amount_minor:"100000",line_count:1,current:true,recorded_at:"2026-11-07T05:15:00Z"}]};
  else if(url.pathname==="/admin/api/v1/advertising/geographic-sources")body={items:[{source_id:source,postal_code:"600001",amount_minor:"100000",currency:"INR"}]};
  else if(url.pathname==="/admin/api/v1/operations"&&req.method()==="POST"){
   const raw=req.postData()??"",correlation=req.headers()["x-correlation-id"]??"";requests.push({body:raw,correlation});
   if(lose){lose=false;await route.abort("failed");return;}
   const command=JSON.parse(raw) as AdminOperationInput;
   body={...operationPage.changes[0],country:adminSession.selected_country,requested_by:adminSession.subject_id,command:{...command,correlation_id:correlation,payload:{...command.payload,binding_sha256:"a".repeat(64)}}};
  }else{await route.fulfill({status:404,contentType:"application/json",body:"{}"});return;}
  await route.fulfill({status:req.method()==="POST"?201:200,contentType:"application/json",body:JSON.stringify(body)});
 });
 await page.goto("/advertising");await page.getByRole("button",{name:"View geographic allocations"}).click();
 await expect(page.getByRole("heading",{name:"Verified geographic revenue"})).toBeVisible();
 await page.getByRole("button",{name:"Review postal sources for revision 1"}).click();await expect(page.getByText(source,{exact:true})).toBeVisible();
 await page.getByLabel("Geographic allocation evidence reference").fill("independent-postal-proof");await page.getByLabel("Geographic allocation approval reason").fill("Verified postal earnings for independent approval");
 const accessibility=await new AxeBuilder({page}).analyze();expect(accessibility.violations.filter(v=>v.impact==="serious"||v.impact==="critical")).toEqual([]);
 expect(await page.evaluate(()=>document.documentElement.scrollWidth>window.innerWidth)).toBe(false);
 await page.evaluate(()=>{for(const element of document.querySelectorAll<HTMLElement>(".table-scroll"))element.scrollLeft=0;if(document.activeElement instanceof HTMLElement)document.activeElement.blur();window.scrollTo(0,0);});
 await page.screenshot({path:info.outputPath("geographic-revenue.png"),fullPage:true});
 await page.getByRole("button",{name:"Request geographic allocation approval"}).click();await expect(page.getByRole("alert")).toContainText("outcome could not be confirmed");
 await expect(page.getByRole("button",{name:"View geographic allocations"})).toBeDisabled();
 await page.getByRole("button",{name:"Retry original allocation request"}).click();await expect(page.getByRole("status").filter({hasText:"Allocation requested"})).toContainText("Allocation requested");
 expect(requests).toHaveLength(2);expect(requests[0]).toEqual(requests[1]);
 expect(JSON.parse(requests[0]?.body??"{}")).toMatchObject({domain:"POLICY",action:"ATTRIBUTE_AD_GEOGRAPHIC_REVENUE",target_id:original,payload:{allocation_reference:"independent-postal-proof",expected_revision:1}});
});
