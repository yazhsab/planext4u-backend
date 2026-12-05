import AxeBuilder from "@axe-core/playwright";
import {expect,test} from "@playwright/test";
import type {AdminOperationChange,AdminOperationInput,AdminSession} from "../src/api/client";
import {adminSession} from "../src/test/fixtures";

// The operator's browser zone must not change the product's India financial dates.
test.use({timezoneId:"America/Los_Angeles",locale:"en-US",serviceWorkers:"block"});
const session:AdminSession={...adminSession,allowed_countries:["IN"],permissions:["READ","PUBLISH"].map(action=>({section:"PROGRAM_SETUP",action,allowed:true})),navigation:[
 {id:"advertising",label:"Advertising",path:"/advertising",capability:"admin.policy.manage"},
 {id:"operations",label:"Operations",path:"/operations",capability:"admin.operations.read"},
]};
const original=`change-${"a".repeat(64)}`,fee=`change-${"b".repeat(64)}`,proposal=`change-${"c".repeat(64)}`;
const statement={change_id:fee,original_change_id:original,revision:2,provider:"ADMOB",currency:"INR",policy_id:"d".repeat(64),recognition_basis:"NET_SETTLED_CASH",
 gross_amount_minor:"10350000",cash_amount_minor:"9000000",original_accounting_minor:"10000000",fee_expense_minor:"100000",tax_expense_minor:"50000",tax_receivable_minor:"200000",
 statement_finalized_at:"2026-11-07T18:45:00.123456789Z",confirmed_at:"2026-11-07T19:00:00.123456789Z",recorded_at:"2026-11-07T19:01:00Z"};
const charges={change_id:fee,items:[
 {id:"1".repeat(64),kind:"FEE",treatment:"EXPENSE",document_id:"4".repeat(64),amount_minor:"100000",assessed_at:"2026-11-07T18:30:00Z"},
 {id:"2".repeat(64),kind:"TAX",treatment:"EXPENSE",tax_jurisdiction:"IN",document_id:"5".repeat(64),amount_minor:"50000",assessed_at:"2026-11-07T18:30:00Z"},
 {id:"3".repeat(64),kind:"TAX",treatment:"RECOVERABLE_ASSET",tax_jurisdiction:"IN",document_id:"6".repeat(64),amount_minor:"200000",assessed_at:"2026-11-07T18:30:00Z"},
]};

test("India fee statements retain cash, separate tax assets and recover one independent approval",async({page},info)=>{
 let activeSession=session,pending:AdminOperationChange|undefined,configured=true;
 const proposals:{body:string;correlation:string}[]=[],decisions:unknown[]=[],unexpected:string[]=[];
 await page.route("**/admin/api/**",async route=>{
  const request=route.request(),url=new URL(request.url()),method=request.method();
  const send=(body:unknown,status=200)=>route.fulfill({status,contentType:"application/json",body:JSON.stringify(body)});
  if(method==="GET"&&url.pathname==="/admin/api/v1/session")return send(activeSession);
  if(method==="GET"&&url.pathname==="/admin/api/v1/advertising")return send({provider_configured:false,diagnostics_configured:false,report_state:"UNCONFIGURED",policies_truncated:false,reports_truncated:false,imports_truncated:false,diagnostics_truncated:false,policies:[],reports:[],imports:[],diagnostics:[],reports_basis:"GOOGLE_REPORTED_ESTIMATE",recognized_revenue:false});
  if(method==="GET"&&["/admin/api/v1/advertising/split-credit-settlements","/admin/api/v1/advertising/zero-cash-settlements"].includes(url.pathname))return send({configured:false,items:[]});
  if(method==="GET"&&url.pathname==="/admin/api/v1/advertising/cash-receipts")return send({configured:false,adjustments_configured:false,items:[{id:original,change_id:original,provider:"ADMOB",currency:"INR",amount_minor:"9000000",adjusted_amount_minor:"0",net_amount_minor:"9000000",finalized_at:"2026-11-03T00:00:00Z",settled_at:"2026-11-04T00:00:00Z",recorded_at:"2026-11-05T00:00:00Z"}]});
  if(method==="GET"&&url.pathname==="/admin/api/v1/advertising/geographic-allocations")return send({configured:false,status:{original_change_id:original,revision:0,currency:"INR",original_minor:"9000000",net_minor:"9000000",cash_current:true,line_count:0},items:[]});
  if(method==="GET"&&url.pathname==="/admin/api/v1/advertising/fee-tax-statements"){
   expect(url.searchParams.get("original_change_id")).toBe(original);return send({configured,current_revision:2,current_change_id:fee,items:[statement]});
  }
  if(method==="GET"&&url.pathname===`/admin/api/v1/advertising/fee-tax-statements/${fee}/charges`)return send(charges);
  if(method==="POST"&&url.pathname==="/admin/api/v1/operations"){
   const raw=request.postData()??"",command=JSON.parse(raw) as AdminOperationInput,correlation=request.headers()["x-correlation-id"]??"";
   proposals.push({body:raw,correlation});expect(request.headers()["x-csrf-token"]).toBe(session.csrf_token);
   pending={id:proposal,revision:1,tenant_id:"tenant-synthetic-001",country:"IN",requested_by:session.subject_id,command:{...command,correlation_id:correlation,payload:{...command.payload,binding_sha256:"e".repeat(64)}},risk:"HIGH",status:"PENDING_APPROVAL",created_at:statement.recorded_at,updated_at:statement.recorded_at};
   return proposals.length===1?route.abort("failed"):send(pending,201);
  }
  if(method==="GET"&&url.pathname==="/admin/api/v1/operations")return send({changes:pending?[pending]:[]});
  if(method==="POST"&&url.pathname===`/admin/api/v1/operations/${proposal}/approve`&&pending){decisions.push(request.postDataJSON());pending={...pending,status:"EXECUTED",revision:2};return send(pending);}
  unexpected.push(`${method} ${url.pathname}${url.search}`);return send({},404);
 });
 await page.goto("/advertising");await page.getByRole("button",{name:"View geographic allocations"}).click();await page.getByRole("button",{name:"Review source fees and taxes"}).click();
 const fees=page.getByRole("region",{name:"Source fees and taxes"});
 await expect(fees.getByText("₹1,03,500.00",{exact:true})).toBeVisible();await expect(fees.getByText("₹2,000.00",{exact:true})).toBeVisible();
 await expect(fees.locator("time").first()).toContainText("08 Nov 2026, 00:15 IST");
 await expect(fees.locator("time").first()).toHaveAttribute("datetime",statement.statement_finalized_at);
 await fees.getByRole("button",{name:"Review charges for revision 2"}).click();const breakdown=fees.getByRole("region",{name:"Charges for fee revision 2"});
 await expect(breakdown.getByText("6".repeat(64),{exact:true})).toBeVisible();await expect(breakdown.getByText("Recoverable tax asset",{exact:true})).toBeVisible();
 expect(await breakdown.textContent()).not.toMatch(/statement_reference|document_reference|account_confirmation_reference/);
 const accessibility=await new AxeBuilder({page}).analyze();expect(accessibility.violations.filter(v=>v.impact==="serious"||v.impact==="critical")).toEqual([]);
 expect(await page.evaluate(()=>document.documentElement.scrollWidth>window.innerWidth)).toBe(false);
 await page.evaluate(()=>{if(document.activeElement instanceof HTMLElement)document.activeElement.blur();window.scrollTo(0,0);});
 await page.screenshot({path:info.outputPath("india-fee-tax-review.png"),fullPage:true});
 const form=fees.getByRole("form",{name:"Request fee and tax approval"});
 await form.getByLabel("Fee and tax statement reference").fill("publisher:fee-statement-001");await form.getByLabel("Independent accounting confirmation reference").fill("account:fee-confirmation-001");await form.getByLabel("Fee and tax approval reason").fill("Verify the complete statement with independent accounting evidence");
 await form.getByRole("button",{name:"Request independent fee approval"}).click();await expect(form.getByRole("alert")).toContainText("outcome could not be confirmed");
 await expect(page.getByRole("button",{name:"View geographic allocations"})).toBeDisabled();await expect(page.getByRole("button",{name:"Hide source fees and taxes"})).toBeDisabled();await expect(form.getByLabel("Fee and tax statement reference")).toBeDisabled();
 await form.getByRole("button",{name:"Retry original fee request"}).click();await expect(form.getByRole("status")).toContainText("A different administrator must approve it");
 expect(proposals).toHaveLength(2);expect(proposals[1]).toEqual(proposals[0]);
 expect(JSON.parse(proposals[0]?.body??"{}")).toMatchObject({domain:"POLICY",action:"RECONCILE_AD_FEE_TAX_STATEMENT",target_id:original,payload:{statement_reference:"publisher:fee-statement-001",account_confirmation_reference:"account:fee-confirmation-001",expected_revision:2}});
 await form.getByRole("link",{name:"Review privileged operations"}).click();await expect(page.getByText("Awaiting another administrator")).toBeVisible();
 activeSession={...session,subject_id:"independent-india-fee-approver"};await page.goto("/operations");await page.getByText("Review",{exact:true}).click();
 await expect(page.getByText("account:fee-confirmation-001",{exact:true})).toBeVisible();await expect(page.getByText("Reviewed fee/tax revision 2",{exact:true})).toBeVisible();
 await expect(page.locator("time").first()).toContainText("08 Nov 2026, 00:31 IST");
 await page.evaluate(()=>{if(document.activeElement instanceof HTMLElement)document.activeElement.blur();window.scrollTo(0,0);});
 await page.screenshot({path:info.outputPath("india-fee-tax-approval.png"),fullPage:true});
 await page.getByRole("button",{name:"Approve",exact:true}).click();await expect(page.getByText("Executed",{exact:true})).toBeVisible();expect(decisions).toEqual([{expected_revision:1}]);
 configured=false;await page.goto("/advertising");await page.getByRole("button",{name:"View geographic allocations"}).click();await page.getByRole("button",{name:"Review source fees and taxes"}).click();
 await expect(page.getByText("₹1,03,500.00",{exact:true})).toBeVisible();await expect(page.getByRole("form",{name:"Request fee and tax approval"})).toHaveCount(0);expect(unexpected).toEqual([]);
});
