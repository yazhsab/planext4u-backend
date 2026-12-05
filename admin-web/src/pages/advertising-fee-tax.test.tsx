import {fireEvent,render,screen,waitFor,within} from "@testing-library/react";
import {QueryClient,QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter} from "react-router";
import {afterEach,describe,expect,it,vi} from "vitest";
import {type AdminOperationInput,type AdminSession} from "../api/client";
import {advertisingFeeTaxAction,type AdvertisingFeeTaxPage} from "../api/advertising-fee-tax";
import {adminSession,operationPage} from "../test/fixtures";
import {AdvertisingFeeTax} from "./advertising-fee-tax";
import {AdvertisingGeographicRevenue} from "./advertising-geography";
import {App} from "../app";

const original=`change-${"a".repeat(64)}`,approved=`change-${"b".repeat(64)}`,older=`change-${"c".repeat(64)}`;
const receipt={change_id:approved,original_change_id:original,revision:2,provider:"ADMOB",currency:"INR" as const,policy_id:"d".repeat(64),recognition_basis:"NET_SETTLED_CASH" as const,
 gross_amount_minor:"10350000",cash_amount_minor:"9000000",original_accounting_minor:"10000000",fee_expense_minor:"100000",tax_expense_minor:"50000",tax_receivable_minor:"200000",
 statement_finalized_at:"2026-11-07T18:45:00.123456789Z",confirmed_at:"2026-11-07T19:00:00.123456789Z",recorded_at:"2026-11-07T19:01:00Z"};
const page:AdvertisingFeeTaxPage={configured:true,current_revision:2,current_change_id:approved,items:[receipt]};
const charges={change_id:approved,items:[
 {id:"1".repeat(64),kind:"FEE",treatment:"EXPENSE",document_id:"4".repeat(64),amount_minor:"100000",assessed_at:"2026-11-07T18:30:00Z"},
 {id:"2".repeat(64),kind:"TAX",treatment:"EXPENSE",tax_jurisdiction:"IN",document_id:"5".repeat(64),amount_minor:"50000",assessed_at:"2026-11-07T18:30:00Z"},
 {id:"3".repeat(64),kind:"TAX",treatment:"RECOVERABLE_ASSET",tax_jurisdiction:"IN",document_id:"6".repeat(64),amount_minor:"200000",assessed_at:"2026-11-07T18:30:00Z"},
]};
const reason="Verify the complete statement with independent accounting evidence";
afterEach(()=>{vi.restoreAllMocks();vi.unstubAllGlobals();});

function start(options:{session?:AdminSession;page?:unknown;charges?:unknown;outage?:boolean;paged?:boolean;lose?:boolean;reject?:number;replyMismatch?:string;geography?:boolean;blocked?:boolean}={}){
 const session=options.session??adminSession,requests:{input:AdminOperationInput;body:string;correlation:string}[]=[],urls:string[]=[],pending=vi.fn();
 let current:unknown=options.page??page;let lose=options.lose??false,reject=options.reject;
 const client=new QueryClient({defaultOptions:{queries:{retry:false}}});
 vi.stubGlobal("fetch",vi.fn((input:unknown,init?:RequestInit)=>{
  const url=String(input);urls.push(url);
  if(init?.method==="POST"){
   const body=typeof init.body==="string"?init.body:"",command=JSON.parse(body) as AdminOperationInput,correlation=new Headers(init.headers).get("X-Correlation-ID")??"";
   requests.push({input:command,body,correlation});
   if(lose){lose=false;return Promise.reject(new Error("Lost response"));}
   if(reject)return Promise.resolve(new Response(null,{status:reject}));
   const payload:Record<string,unknown>={...command.payload,binding_sha256:"e".repeat(64)};
   const response={...operationPage.changes[0],country:session.selected_country,requested_by:session.subject_id,command:{...command,correlation_id:correlation,payload}};
   const mismatch=options.replyMismatch;
   if(mismatch==="country")response.country="SG";
   if(mismatch==="requester")response.requested_by="someone-else";
   if(mismatch==="risk")response.risk="STANDARD";
   if(mismatch==="target")response.command.target_id=older;
   if(mismatch==="reason")response.command.reason="A different request reason";
   if(mismatch==="correlation")response.command.correlation_id="different-correlation";
   if(mismatch==="action")response.command.action="UPSERT";
   if(mismatch==="payload")response.command.payload.statement_reference="substituted-statement";
   if(mismatch==="binding")response.command.payload.binding_sha256="invalid";
   return Promise.resolve(Response.json(response));
  }
  if(url.includes("/charges"))return Promise.resolve(Response.json(options.charges??charges));
  if(url.includes("fee-tax-statements")){
   if(options.outage)return Promise.resolve(new Response(null,{status:503}));
   return Promise.resolve(Response.json(url.includes("before_change_id")?{...page,items:[{...receipt,change_id:older,revision:1}]}:options.paged?{...page,next_before_change_id:approved}:current));
  }
  return Promise.resolve(Response.json({configured:true,status:{original_change_id:original,revision:0,currency:"INR",original_minor:"10000000",net_minor:"10000000",cash_current:true,line_count:0},items:[]}));
 }));
 render(<QueryClientProvider client={client}><MemoryRouter>{options.geography?<AdvertisingGeographicRevenue session={session} original={original} onPending={pending}/>:<AdvertisingFeeTax session={session} original={original} onPending={pending} blocked={options.blocked}/>}</MemoryRouter></QueryClientProvider>);
 return{requests,urls,pending,client,setPage:(value:unknown)=>{current=value;},setReject:(value:number|undefined)=>{reject=value;}};
}
async function fill(){
 const form=await screen.findByRole("form",{name:"Request fee and tax approval"});
 for(const[label,value]of [["Fee and tax statement reference","publisher:fee-statement-001"],["Independent accounting confirmation reference","account:fee-confirmation-001"],["Fee and tax approval reason",reason]])fireEvent.change(within(form).getByLabelText(label??""),{target:{value}});
 return form;
}
async function send(){const form=await fill();fireEvent.click(within(form).getByRole("button",{name:"Request independent fee approval"}));return form;}

describe("India source fee and tax review",()=>{
 it("shows separate INR components, Indian grouping, and IST across the UTC date boundary",async()=>{
  const{urls}=start({page:{...page,configured:false}});
  await screen.findByText("Gross before source charges");
  for(const[label,value]of [["Gross before source charges","₹1,03,500.00"],["Actual settled cash","₹90,000.00"],["Recovered prior corrections","₹10,000.00"],["Fee expense","₹1,000.00"],["Tax expense","₹500.00"],["Recoverable tax asset","₹2,000.00"]]){
   expect(screen.getByText(label??"").nextElementSibling).toHaveTextContent(value??"");
  }
  expect(screen.getByText(/08 Nov 2026, 00:15 IST/)).toHaveAttribute("dateTime",receipt.statement_finalized_at);
  expect(screen.getByText(/08 Nov 2026, 00:30 IST/)).toBeVisible();
  expect(screen.queryByRole("form")).not.toBeInTheDocument();
  expect(urls).toContain(`/admin/api/v1/advertising/fee-tax-statements?original_change_id=${original}`);
  fireEvent.click(screen.getByRole("button",{name:"Review charges for revision 2"}));
  const breakdown=await screen.findByRole("region",{name:"Charges for fee revision 2"});
  expect(await within(breakdown).findByText("4".repeat(64))).toBeVisible();
  expect(within(breakdown).getByText("Recoverable tax asset")).toBeVisible();
  expect(within(breakdown).getAllByText("IN")).toHaveLength(2);
  expect(breakdown).not.toHaveTextContent(/publisher:|account:|document_reference/);
 });
 it("submits only evidence references and the reviewed revision for independent approval",async()=>{
  const{requests,pending}=start();const form=await send();
  expect(await within(form).findByRole("status")).toHaveTextContent("A different administrator must approve");
  expect(requests[0]?.input).toEqual({domain:"POLICY",action:advertisingFeeTaxAction,target_id:original,reason,payload:{statement_reference:"publisher:fee-statement-001",account_confirmation_reference:"account:fee-confirmation-001",expected_revision:2}});
  expect(requests[0]?.correlation).toMatch(/^admin-web-/);expect(pending).toHaveBeenLastCalledWith(false);
  expect(within(form).queryByLabelText(/Amount|Tax rate|Classification/)).not.toBeInTheDocument();
  fireEvent.click(within(form).getByRole("button",{name:"Start another fee review"}));
  expect(within(form).getByLabelText("Fee and tax statement reference")).toHaveValue("");
 });
 it("retains the exact request, revision and correlation after a lost response and background changes",async()=>{
  const{requests,pending,client,setPage}=start({lose:true});const form=await send();
  expect(await within(form).findByRole("alert")).toHaveTextContent("could not be confirmed");
  expect(within(form).getByLabelText("Fee and tax statement reference")).toBeDisabled();
  expect(screen.getByRole("button",{name:"Refresh fee and tax history"})).toBeDisabled();
  expect(pending).toHaveBeenLastCalledWith(true);
  setPage({...page,configured:false,current_revision:3,current_change_id:older,items:[{...receipt,revision:3,change_id:older}]});
  await client.refetchQueries({queryKey:["admin","advertising","fee-tax"]});
  expect(within(form).getByText(/Reviewed revision: 2/)).toBeVisible();
  fireEvent.click(within(form).getByRole("button",{name:"Retry original fee request"}));
  expect(await within(form).findByRole("status")).toHaveTextContent("A different administrator");
  expect(requests).toHaveLength(2);expect(requests[1]).toEqual(requests[0]);
  expect(within(form).getByRole("button",{name:"Start another fee review"})).toBeDisabled();
  expect(pending).toHaveBeenLastCalledWith(false);
 });
 it.each(["country","requester","risk","target","reason","correlation","action","payload","binding"])("keeps an unmatched %s acknowledgement unresolved",async replyMismatch=>{
  const{pending}=start({replyMismatch});const form=await send();
  expect(await within(form).findByRole("alert")).toHaveTextContent("could not be matched");
  expect(within(form).getByRole("button",{name:"Retry original fee request"})).toBeEnabled();
  expect(within(form).queryByRole("status")).not.toBeInTheDocument();expect(pending).toHaveBeenLastCalledWith(true);
 });
 it("clears a definitive initial rejection but retains an uncertain request through a later rejection",async()=>{
  const{requests,pending,setReject}=start({lose:true});const form=await send();await within(form).findByRole("alert");
  setReject(403);fireEvent.click(within(form).getByRole("button",{name:"Retry original fee request"}));
  await waitFor(()=>{expect(requests).toHaveLength(2);});
  expect(await within(form).findByRole("alert")).toHaveTextContent("could not be confirmed");expect(pending).toHaveBeenLastCalledWith(true);
  setReject(undefined);fireEvent.click(within(form).getByRole("button",{name:"Retry original fee request"}));await within(form).findByRole("status");expect(requests[2]).toEqual(requests[0]);
 });
 it.each([403,409,422])("allows correction after a definitive first rejection %i",async reject=>{
  const{pending}=start({reject});const form=await send();expect(await within(form).findByRole("alert")).toHaveTextContent("was rejected");
  expect(within(form).getByLabelText("Fee and tax statement reference")).toBeEnabled();expect(pending).toHaveBeenLastCalledWith(false);
 });
 it("rejects an invalid reference or reason without sending a command",async()=>{
  const{requests}=start();const form=await fill();fireEvent.change(within(form).getByLabelText("Fee and tax statement reference"),{target:{value:"invalid with spaces"}});fireEvent.submit(form);
  expect(await within(form).findByRole("alert")).toHaveTextContent("Enter both opaque references");expect(requests).toHaveLength(0);
 });
 it("pages immutable history while retaining the current revision",async()=>{
  const{urls}=start({paged:true});fireEvent.click(await screen.findByRole("button",{name:"Older fee statements"}));
  expect(await screen.findByText(/Revision 1 · Historical statement/)).toBeVisible();
  expect(screen.getByText(/Approved fee\/tax revision:/)).toHaveTextContent("2");
  expect(urls).toContain(`/admin/api/v1/advertising/fee-tax-statements?original_change_id=${original}&before_change_id=${approved}`);
  fireEvent.click(screen.getByRole("button",{name:"Newer fee statements"}));expect(await screen.findByText(/Revision 2 · Current approved statement/)).toBeVisible();
  fireEvent.click(screen.getByRole("button",{name:"Refresh fee and tax history"}));await waitFor(()=>{expect(urls.filter(url=>url.endsWith(original)).length).toBeGreaterThan(1);});
 });
 it("distinguishes verified zero charges and no history from an outage",async()=>{
  start({page:{configured:true,current_revision:0,items:[]}});expect(await screen.findByText("No approved fee or tax statements for this settlement.")).toBeVisible();
  expect(screen.getByRole("button",{name:"Request independent fee approval"})).toBeEnabled();
 });
 it("shows an explicitly empty charge statement",async()=>{
  start({page:{...page,items:[{...receipt,gross_amount_minor:receipt.original_accounting_minor,fee_expense_minor:"0",tax_expense_minor:"0",tax_receivable_minor:"0"}]},charges:{change_id:approved,items:[]}});
  fireEvent.click(await screen.findByRole("button",{name:"Review charges for revision 2"}));expect(await screen.findByText("The complete approved statement confirms no source charges.")).toBeVisible();
 });
 it.each([
  {items:[{...receipt,original_change_id:older}]},{items:[receipt,receipt]},
  {items:[{...receipt,currency:"USD"}]},{items:[{...receipt,gross_amount_minor:"10350001"}]},
  {items:[{...receipt,cash_amount_minor:"10000001"}]},{items:[{...receipt,fee_expense_minor:"9007199254740992"}]},
  {items:[{...receipt,revision:3}]},{current_change_id:older},{current_revision:0},{items:[]},
 ])("does not treat malformed accounting history as zero: %j",async mutation=>{
  start({page:{...page,...mutation}});expect(await screen.findByRole("alert")).toHaveTextContent("could not be verified");
  expect(screen.queryByText("No approved fee or tax statements for this settlement.")).not.toBeInTheDocument();expect(screen.queryByRole("form")).not.toBeInTheDocument();
 });
 it("does not enable requests while history is unavailable",async()=>{
  start({outage:true});expect(await screen.findByRole("alert")).toHaveTextContent("could not be verified");expect(screen.queryByRole("form")).not.toBeInTheDocument();
 });
 it.each([
  {change_id:older,items:charges.items},{change_id:approved,items:[charges.items[0],charges.items[0]]},
  {change_id:approved,items:[{...charges.items[0],treatment:"RECOVERABLE_ASSET"}]},
  {change_id:approved,items:[]},{change_id:approved,items:[{...charges.items[1],tax_jurisdiction:undefined}]},
 ])("withholds unmatched or incorrectly classified charge details: %j",async invalid=>{
  start({charges:invalid});fireEvent.click(await screen.findByRole("button",{name:"Review charges for revision 2"}));expect(await screen.findByRole("alert")).toHaveTextContent("could not be matched");
 });
 it.each([
  {...adminSession,permissions:[{section:"PROGRAM_SETUP",action:"READ",allowed:true}]},
  {...adminSession,assurance:{...adminSession.assurance,fresh_auth:false}},
  {...adminSession,assurance:{...adminSession.assurance,mfa_satisfied:false}},
 ])("requires publication permission and current MFA for requests",async session=>{
  start({session});expect(await screen.findByRole("button",{name:"Request independent fee approval"})).toBeDisabled();expect(screen.getByText("Gross before source charges")).toBeVisible();
 });
 it.each([
  {...adminSession,selected_country:"SG"},
  {...adminSession,permissions:[{section:"PROGRAM_SETUP",action:"READ",allowed:false}]},
 ])("does not load India fee evidence outside the authorized scope",async session=>{
  const{urls}=start({session});expect(await screen.findByText("Fee and tax review is restricted for this role.")).toBeVisible();expect(urls).toHaveLength(0);
 });
 it("stops new revisions at the owner's revision limit",async()=>{
  start({page:{...page,current_revision:10000,items:[{...receipt,revision:10000}]}});expect(await screen.findByRole("button",{name:"Request independent fee approval"})).toBeDisabled();
 });
 it("blocks requests while another settlement operation is unresolved",async()=>{
  start({blocked:true});expect(await screen.findByRole("button",{name:"Request independent fee approval"})).toBeDisabled();
 });
 it("opens fees from geographic review and freezes conflicting requests until exact recovery",async()=>{
  const{urls,pending}=start({geography:true,lose:true});await screen.findByRole("form",{name:"Request geographic revenue allocation"});
  expect(urls.some(url=>url.includes("fee-tax-statements"))).toBe(false);
  fireEvent.click(screen.getByRole("button",{name:"Review source fees and taxes"}));const form=await send();await within(form).findByRole("alert");
  expect(screen.getByRole("button",{name:"Hide source fees and taxes"})).toBeDisabled();expect(screen.getByRole("button",{name:"Refresh geographic revenue"})).toBeDisabled();expect(screen.getByRole("button",{name:"Request geographic allocation approval"})).toBeDisabled();
  expect(pending).toHaveBeenLastCalledWith(true);fireEvent.click(within(form).getByRole("button",{name:"Retry original fee request"}));await within(form).findByRole("status");
  expect(screen.getByRole("button",{name:"Hide source fees and taxes"})).toBeEnabled();expect(screen.getByRole("button",{name:"Request geographic allocation approval"})).toBeEnabled();
 });
});

function approval(options:{self?:boolean;malformed?:boolean;stale?:boolean;readOnly?:boolean;foreign?:boolean}={}){
 const baseline=operationPage.changes[0],requests:unknown[]=[];
 if(!baseline)throw new Error("Missing operation fixture");
 const session={...adminSession,...(options.stale?{assurance:{...adminSession.assurance,fresh_auth:false}}:{}),...(options.readOnly?{permissions:[{section:"PROGRAM_SETUP",action:"READ",allowed:true}]}:{})};
 let change={...baseline,country:options.foreign?"SG":"IN",requested_by:options.self?session.subject_id:"independent-requester",command:{...baseline.command,domain:"POLICY" as const,action:advertisingFeeTaxAction,target_id:original,payload:{statement_reference:"publisher:fee-statement-001",account_confirmation_reference:"account:fee-confirmation-001",expected_revision:2,binding_sha256:options.malformed?"invalid":"e".repeat(64)}}};
 vi.stubGlobal("fetch",vi.fn((input:unknown,init?:RequestInit)=>{
  if(String(input).includes("/operations")){
   if(init?.method==="POST"){requests.push(JSON.parse(typeof init.body==="string"?init.body:"{}"));change={...change,status:"EXECUTED",revision:2};return Promise.resolve(Response.json(change));}
   return Promise.resolve(Response.json({...operationPage,changes:[change]}));
  }return Promise.resolve(Response.json(session));
 }));
 render(<QueryClientProvider client={new QueryClient({defaultOptions:{queries:{retry:false}}})}><MemoryRouter initialEntries={["/operations"]}><App/></MemoryRouter></QueryClientProvider>);
 return requests;
}
describe("independent India fee and tax approval",()=>{
 it("shows bound evidence and reviewed fee revision, with the operation date in IST",async()=>{
  const requests=approval();fireEvent.click(await screen.findByText("Review",{exact:true}));
  expect(screen.getByText("publisher:fee-statement-001")).toBeVisible();expect(screen.getByText("account:fee-confirmation-001")).toBeVisible();expect(screen.getByText("Reviewed fee/tax revision 2")).toBeVisible();
  expect(screen.getByText(/27 Aug 2026, 12:10 IST/)).toBeVisible();
  fireEvent.click(screen.getByRole("button",{name:"Approve"}));await waitFor(()=>{expect(requests).toEqual([{expected_revision:1}]);});
 });
 it.each([{malformed:true},{stale:true},{readOnly:true},{foreign:true}])("rejects invalid approval authority or evidence: %j",async options=>{
  approval(options);fireEvent.click(await screen.findByText("Review",{exact:true}));expect(screen.getByRole("button",{name:"Approve"})).toBeDisabled();
  expect(screen.queryByText("account:fee-confirmation-001")).not.toBeInTheDocument();
 });
 it("does not allow the requester to approve their own statement",async()=>{
  approval({self:true});expect(await screen.findByText("Awaiting another administrator")).toBeVisible();expect(screen.queryByRole("button",{name:"Approve"})).not.toBeInTheDocument();
 });
});
