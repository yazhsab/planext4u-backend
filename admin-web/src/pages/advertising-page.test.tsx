import {fireEvent,render,screen,waitFor,within} from "@testing-library/react";
import {QueryClient,QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter,Outlet,Route,Routes} from "react-router";
import {afterEach,describe,expect,it,vi} from "vitest";
import {type AdminOperationInput,type AdminSession} from "../api/client";
import {type AdvertisingCashReceipt,displayMicros} from "../api/advertising";
import {adminSession,operationPage} from "../test/fixtures";
import {AdvertisingPage} from "./advertising-page";
const id="10000000-0000-4000-8000-000000000001";
const terms={expected_revision:0,platform:"Android",application_scope:"CUSTOMER",placement:"HOME_BANNER",enabled:true,publisher_id:"pub-1234567890123456",app_id:"ca-app-pub-1234567890123456~1234567890",ad_unit_id:"ca-app-pub-1234567890123456/1234567891",format:"BANNER",currency:"INR",reporting_time_zone:"America/Los_Angeles",advertising_consent_policy_version:"ads-v1",analytics_consent_policy_version:"analytics-v1",diagnostic_daily_limit:100,diagnostic_retention_days:7};
const report={id,policy_id:id,policy_revision:1,request:{publisher_id:terms.publisher_id,app_id:terms.app_id,platform:"Android",country:"IN",currency:"INR",start_date:"2026-10-01",end_date:"2026-10-02"},reporting_time_zone:terms.reporting_time_zone,rows:[],impressions:"100",clicks:"1",estimated_earnings_micros:"9007199254740993123456",warning_types:[],matching_row_count:"0",complete:true,evidence_sha256:"a".repeat(64),basis:"GOOGLE_REPORTED_ESTIMATE",recognized_revenue:false,retrieved_at:"2026-11-05T00:00:00Z"};
const currentChange=`change-${"a".repeat(64)}`, olderChange=`change-${"b".repeat(64)}`;
const cashReceipt={id:currentChange,change_id:currentChange,provider:"ADMOB",currency:"INR",amount_minor:"900719925474099301",
 finalized_at:"2026-11-03T00:00:00Z",settled_at:"2026-11-04T00:00:00Z",recorded_at:"2026-11-05T00:00:00Z"};
type CashPage = {configured:boolean; items:AdvertisingCashReceipt[]; next_before_change_id?:string};
type ReportFixture = Omit<typeof report, "warning_types"> & {
 warning_types:string[];
 performance?: {impression_ctr_basis_points:string; estimated_ecpm_micros:string};
};
function start(options:{empty?:boolean;session?:AdminSession;failImport?:boolean;unavailable?:boolean;cash?:CashPage;olderCash?:CashPage;loseCashRequest?:boolean;reports?:ReportFixture[]}={}) {
 const proposals:AdminOperationInput[]=[], imports:{body:string;key:string}[]=[], cashURLs:string[]=[], cashRequests:{body:string;correlation:string}[]=[];
 const session=options.session??adminSession;
 let fail=options.failImport??false, loseCash=options.loseCashRequest??false;
 const fetcher=vi.fn((input:unknown,init?:RequestInit)=>{
  const url=String(input), body=typeof init?.body==="string"?init.body:"", headers=new Headers(init?.headers);
  if(url.endsWith("/reports/import")) {
   imports.push({body,key:headers.get("Idempotency-Key")??""});
   if(fail){fail=false;return Promise.reject(new Error("Lost response"));}
   return Promise.resolve(Response.json(report));
  }
  if(url.startsWith("/admin/api/v1/advertising/cash-receipts")) {
   cashURLs.push(url);
   const page=url.includes("?before_change_id=")?options.olderCash:options.cash;
   return Promise.resolve(page?Response.json(page):new Response(null,{status:404}));
  }
  if(init?.method==="POST") {
   const command=JSON.parse(body) as AdminOperationInput;
   proposals.push(command);
   if(command.action==="RECONCILE_AD_CASH_RECEIPT") {
    const correlation=headers.get("X-Correlation-ID")??"";
    cashRequests.push({body,correlation});
    if(loseCash){loseCash=false;return Promise.reject(new Error("Lost response"));}
    return Promise.resolve(Response.json({...operationPage.changes[0],country:session.selected_country,requested_by:session.subject_id,
      command:{...command,correlation_id:correlation,payload:{...command.payload,binding_sha256:"a".repeat(64)}}}));
   }
   return Promise.resolve(Response.json(operationPage.changes[0]));
  }
  if(options.unavailable)return Promise.resolve(new Response("private source error",{status:503}));
  return Promise.resolve(Response.json({provider_configured:false,diagnostics_configured:false,report_state:"UNCONFIGURED",policies_truncated:false,reports_truncated:false,imports_truncated:false,diagnostics_truncated:false,policies:options.empty?[]:[{policy:{id,tenant_id:id,country:"IN",revision:1,terms,created_at:"2026-11-05T00:00:00Z"},verification_state:"VERIFIED"}],reports:options.reports??[],imports:[],diagnostics:[],reports_basis:"GOOGLE_REPORTED_ESTIMATE",recognized_revenue:false}));
 });
 vi.stubGlobal("fetch",fetcher);
 render(<QueryClientProvider client={new QueryClient({defaultOptions:{queries:{retry:false}}})}><MemoryRouter><Routes><Route element={<Outlet context={session}/>}><Route index element={<AdvertisingPage/>}/></Route></Routes></MemoryRouter></QueryClientProvider>);
 return {fetcher,proposals,imports,cashURLs,cashRequests};
}
afterEach(()=>{vi.restoreAllMocks();vi.unstubAllGlobals();});
const change=(root:HTMLElement,label:string,value:string)=>{fireEvent.change(within(root).getByLabelText(label),{target:{value}});};
describe("governed advertising workspace",()=>{
 it("starts empty policies disabled without fake publisher IDs",async()=>{start({empty:true});const f=await screen.findByRole("form",{name:"Publish advertising placement"});expect(within(f).getByLabelText("Enable this banner policy")).not.toBeChecked();expect(within(f).getByLabelText("Publisher ID")).toHaveValue("");expect(within(f).getByLabelText("Daily anonymous diagnostic limit")).toHaveValue(null);expect(screen.getByText(/Google report access is not configured/)).toBeInTheDocument();});
 it("preserves immutable placement identity and exact current revision for approval",async()=>{const{proposals}=start();await screen.findByRole("form",{name:"Publish advertising placement"});fireEvent.change(screen.getByLabelText("Placement to edit"),{target:{value:id}});const f=screen.getByRole("form",{name:"Publish advertising placement"});expect(within(f).getByLabelText("Banner location")).toBeDisabled();expect(within(f).getByLabelText("Mobile platform")).toBeDisabled();change(f,"Approval reason","Review exact approved app and country reporting terms");fireEvent.submit(f);await waitFor(()=>{expect(proposals).toHaveLength(1);});expect(proposals[0]).toMatchObject({domain:"POLICY",action:"PUBLISH_AD_PLACEMENT",target_id:id,payload:{...terms,expected_revision:1}});});
 it("rejects mixed publisher app/unit terms before proposing approval",async()=>{const{proposals}=start();await screen.findByRole("form",{name:"Publish advertising placement"});fireEvent.change(screen.getByLabelText("Placement to edit"),{target:{value:id}});const f=screen.getByRole("form",{name:"Publish advertising placement"});change(f,"Banner ad-unit ID","ca-app-pub-1111111111111111/1234567891");change(f,"Approval reason","Review exact approved app and country reporting terms");fireEvent.submit(f);expect(within(f).getByRole("alert")).toHaveTextContent("same AdMob account");expect(proposals).toHaveLength(0);});
 it("retries an uncertain report with original immutable input and key",async()=>{const{imports}=start({failImport:true});const f=await screen.findByRole("form",{name:"Import Google estimate report"});change(f,"Report start date","2026-10-01");change(f,"Report end date","2026-10-02");fireEvent.submit(f);await screen.findByRole("button",{name:"Retry original report request"});expect(within(f).getByLabelText("Report start date")).toBeDisabled();fireEvent.submit(f);await waitFor(()=>{expect(imports).toHaveLength(2);});expect(imports[0]).toEqual(imports[1]);await screen.findByText(/Provider observation imported/);});
 it("requires publication permission and fresh MFA for imports",async()=>{start({session:{...adminSession,permissions:[{section:"PROGRAM_SETUP",action:"READ",allowed:true}]}});const f=await screen.findByRole("form",{name:"Import Google estimate report"});expect(within(f).getByRole("button")).toBeDisabled();expect(screen.getByRole("button",{name:"Request independent approval"})).toBeDisabled();});
 it("never fetches advertising for a role without policy access",()=>{const{fetcher}=start({session:{...adminSession,capabilities:[]}});expect(screen.getByText("Access restricted")).toBeInTheDocument();expect(fetcher).not.toHaveBeenCalled();});
 it("reports an unavailable source separately from zero earnings",async()=>{start({unavailable:true});await screen.findByText("Advertising unavailable");expect(screen.queryByText("No provider report has been imported.")).not.toBeInTheDocument();});
 it("formats signed provider currency millionths exactly beyond floating point range",()=>{expect(displayMicros("9007199254740993123456","INR")).toBe("INR 9,007,199,254,740,993.123456");expect(displayMicros("-1","NGN")).toBe("NGN −0.000001");});
 it("shows per-report CTR and signed estimated eCPM at exact precision",async()=>{
  start({reports:[{...report,performance:{impression_ctr_basis_points:"175",estimated_ecpm_micros:"-9007199254740993123456"}}]});
  const card=await screen.findByRole("article");
  expect(within(card).getByText("Reported impression CTR")).toBeVisible();
  expect(within(card).getByText("1.75%")).toBeVisible();
  expect(within(card).getByText("Estimated eCPM")).toBeVisible();
  expect(within(card).getByText("INR −9,007,199,254,740,993.123456")).toBeVisible();
 });
 it("omits rates for zero-impression and incomplete observations",async()=>{
  const performance={impression_ctr_basis_points:"175",estimated_ecpm_micros:"1000000"};
  start({reports:[
   {...report,complete:false,warning_types:["DATA_DELAYED"],performance},
   {...report,id:"10000000-0000-4000-8000-000000000002",impressions:"0",performance},
  ]});
  expect(await screen.findByText("Performance rates require reported impressions.")).toBeVisible();
  expect(screen.getByText("Incomplete or delayed: DATA_DELAYED")).toBeVisible();
  expect(screen.queryByText("Reported impression CTR")).not.toBeInTheDocument();
 });
 it("keeps a missing cash endpoint separate from estimates and empty receipts",async()=>{
  start();
  await screen.findByText("Cash receipt reconciliation is unavailable in this environment.");
  expect(screen.getByRole("heading",{name:"Google-reported estimates"})).toBeVisible();
  expect(screen.queryByText("No reconciled cash receipts on this page.")).not.toBeInTheDocument();
  expect(screen.queryByRole("form",{name:"Request advertising cash reconciliation"})).not.toBeInTheDocument();
 });
 it("shows historical cash at exact precision when reconciliation is disabled and pages by change ID",async()=>{
  const {cashURLs}=start({cash:{configured:false,items:[cashReceipt],next_before_change_id:currentChange},
   olderCash:{configured:false,items:[{...cashReceipt,id:olderChange,change_id:olderChange,currency:"JPY",amount_minor:"123"}]}});
  const receipts=await screen.findByRole("table",{name:"Reconciled advertising cash receipts"});
  expect(within(receipts).getByText("INR 9,007,199,254,740,993.01")).toBeVisible();
  expect(screen.getByText("Cash receipt reconciliation is unavailable for IN.")).toBeVisible();
  expect(screen.queryByRole("form",{name:"Request advertising cash reconciliation"})).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button",{name:"Older cash receipts"}));
  expect(await screen.findByText("JPY 123")).toBeVisible();
  expect(cashURLs).toEqual(["/admin/api/v1/advertising/cash-receipts",`/admin/api/v1/advertising/cash-receipts?before_change_id=${currentChange}`]);
 });
 it("does not load receipts without program read permission",async()=>{
  const {cashURLs}=start({session:{...adminSession,permissions:[{section:"PROGRAM_SETUP",action:"PUBLISH",allowed:true}]}});
  expect(await screen.findByText("Cash receipt access is restricted for this role.")).toBeVisible();
  expect(cashURLs).toHaveLength(0);
 });
 it("separates a netted deposit's actual bank cash from reclassified earnings",async()=>{
  start({cash:{configured:false,items:[
   {...cashReceipt,amount_minor:"70000",netted_in_amount_minor:"50000",gross_amount_minor:"120000",adjusted_amount_minor:"0",net_amount_minor:"120000"},
   {...cashReceipt,id:olderChange,change_id:olderChange,amount_minor:"100000",netted_in_amount_minor:"0",gross_amount_minor:"100000",adjusted_amount_minor:"50000",net_amount_minor:"50000"},
  ]}});
  const table=await screen.findByRole("table",{name:"Reconciled advertising cash receipts"});
  expect(within(table).getByRole("columnheader",{name:"Cash received"})).toBeVisible();
  expect(within(table).getByRole("columnheader",{name:"Recovered from prior receipts"})).toBeVisible();
  expect(within(table).getByRole("columnheader",{name:"Gross accounting basis"})).toBeVisible();
  expect(within(table).getByRole("columnheader",{name:"Remaining accounting balance"})).toBeVisible();
  const incoming=within(table).getByText(currentChange).closest("tr");
  if(!incoming)throw new Error("Netted deposit row is missing");
  expect(within(incoming).getByText("INR 700.00")).toBeVisible();
  expect(within(incoming).getByText("INR 500.00")).toBeVisible();
  expect(within(incoming).getAllByText("INR 1,200.00")).toHaveLength(2);
  expect(screen.queryByRole("form",{name:"Request advertising cash reconciliation"})).not.toBeInTheDocument();
 });
 it("only proposes exact references and retries an uncertain request with its original command and correlation",async()=>{
  const {proposals,cashRequests}=start({cash:{configured:true,items:[]},loseCashRequest:true});
  const form=await screen.findByRole("form",{name:"Request advertising cash reconciliation"});
  expect(screen.getByText("No reconciled cash receipts on this page.")).toBeVisible();
  change(form,"Provider remittance reference","ADMOB:original");
  change(form,"Bank movement reference","unsafe reference");
  change(form,"Approval reason","Verify the confirmed bank credit");
  fireEvent.submit(form);
  expect(within(form).getByRole("alert")).toHaveTextContent("Enter both exact reference IDs");
  expect(proposals).toHaveLength(0);
  change(form,"Bank movement reference","bank-credit_001");
  fireEvent.submit(form);
  const retry=await within(form).findByRole("button",{name:"Retry original reconciliation request"});
  expect(within(form).getByLabelText("Bank movement reference")).toBeDisabled();
  fireEvent.click(retry);
  const operations=await within(form).findByRole("link",{name:"Review privileged operations"});
  await waitFor(()=>{expect(within(form).getByRole("status")).toHaveTextContent("A different authorized administrator must approve it.");});
  expect(operations).toHaveAttribute("href","/operations");
  expect(proposals).toHaveLength(2);
  expect(proposals[0]).toEqual({domain:"POLICY",action:"RECONCILE_AD_CASH_RECEIPT",target_id:"advertising-cash-receipt",
   reason:"Verify the confirmed bank credit",payload:{remittance_reference:"ADMOB:original",bank_movement_reference:"bank-credit_001"}});
  expect(cashRequests[0]?.correlation).toMatch(/^admin-web-/);
  expect(cashRequests[1]).toEqual(cashRequests[0]);
  expect(screen.getByText("No reconciled cash receipts on this page.")).toBeVisible();
 });
 it.each([
  {...adminSession,permissions:[{section:"PROGRAM_SETUP",action:"READ",allowed:true}]},
  {...adminSession,assurance:{...adminSession.assurance,mfa_satisfied:false}},
 ])("blocks reconciliation without current publication permission or fresh MFA",async(session)=>{
  const {cashRequests}=start({cash:{configured:true,items:[]},session});
  const form=await screen.findByRole("form",{name:"Request advertising cash reconciliation"});
  expect(within(form).getByRole("button")).toBeDisabled();
  expect(within(form).getByLabelText("Bank movement reference")).toBeDisabled();
  fireEvent.submit(form);
  expect(cashRequests).toHaveLength(0);
 });
});
