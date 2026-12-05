import {render,screen,waitFor} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import {QueryClient,QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter} from "react-router";
import {afterEach,describe,expect,it,vi} from "vitest";
import {adminSession,operationPage} from "../test/fixtures";
import {type AdminSession,type AdminOperationInput} from "../api/client";
import {displayGeographicMoney,geographicAllocationAction,type AdvertisingGeographicPage} from "../api/advertising-geography";
import {AdvertisingGeographicRevenue} from "./advertising-geography";
import {App} from "../app";

const original=`change-${"a".repeat(64)}`,allocation=`change-${"b".repeat(64)}`,older=`change-${"c".repeat(64)}`;
const source="1d9fe837-fc0d-4c96-99dc-8980015de170";
const current:AdvertisingGeographicPage={configured:true,status:{original_change_id:original,revision:1,change_id:allocation,currency:"INR",original_minor:"100000",net_minor:"100000",cash_current:true,line_count:100},items:[{change_id:allocation,revision:1,currency:"INR",net_amount_minor:"100000",line_count:100,current:true,recorded_at:"2026-11-07T05:15:00Z"}],next_before_change_id:allocation};
afterEach(()=>{vi.restoreAllMocks();vi.unstubAllGlobals();});
function start(options:{page?:AdvertisingGeographicPage;session?:AdminSession;loseResponse?:boolean;mismatch?:boolean;outage?:boolean}={}){
 const session=options.session??adminSession,requests:{body:string;correlation:string}[]=[],urls:string[]=[];
 let lose=options.loseResponse??false,mismatch=options.mismatch??false;
 const fetcher=vi.fn((input:unknown,init?:RequestInit)=>{
  const url=String(input);urls.push(url);
  if(init?.method==="POST"){
   const body=typeof init.body==="string"?init.body:"",correlation=new Headers(init.headers).get("X-Correlation-ID")??"";requests.push({body,correlation});
   if(lose){lose=false;return Promise.reject(new Error("Lost acknowledgement"));}
   const command=JSON.parse(body) as AdminOperationInput,payload:Record<string,unknown>={...command.payload,binding_sha256:"a".repeat(64)};
   if(mismatch){mismatch=false;payload.allocation_reference="wrong-evidence";}
   return Promise.resolve(Response.json({...operationPage.changes[0],country:session.selected_country,requested_by:session.subject_id,command:{...command,correlation_id:correlation,payload}}));
  }
  if(options.outage)return Promise.resolve(new Response(null,{status:503}));
  if(url.includes("geographic-sources"))return Promise.resolve(Response.json({items:[{source_id:source,postal_code:url.includes("after_postal_code")?"600051":"600001",amount_minor:"1000",currency:"INR"}],...(url.includes("after_postal_code")?{}:{next_after_postal_code:"600001"})}));
  return Promise.resolve(Response.json(url.includes("before_change_id")?{...current,items:[{...current.items[0],change_id:older,revision:1,current:false}],next_before_change_id:undefined}:options.page??current));
 });
 vi.stubGlobal("fetch",fetcher);const pending=vi.fn();
 render(<QueryClientProvider client={new QueryClient({defaultOptions:{queries:{retry:false}}})}><MemoryRouter><AdvertisingGeographicRevenue session={session} original={original} onPending={pending}/></MemoryRouter></QueryClientProvider>);
 return{requests,urls,pending,fetcher};
}
async function fill(){await screen.findByRole("form",{name:"Request geographic revenue allocation"});await userEvent.type(screen.getByLabelText("Geographic allocation evidence reference"),"verified-postal-allocation");await userEvent.type(screen.getByLabelText("Geographic allocation approval reason"),"Independent postal cash evidence review");}

function startApproval(options:{session?:AdminSession;malformed?:boolean;self?:boolean}={}){
 const session=options.session??adminSession,baseline=operationPage.changes.at(0),requests:unknown[]=[];
 if(!baseline)throw new Error("Missing operation fixture");
 let change={...baseline,requested_by:options.self?session.subject_id:"independent-requester",command:{...baseline.command,domain:"POLICY" as const,action:geographicAllocationAction,target_id:original,payload:{allocation_reference:"verified-postal-allocation",expected_revision:1,binding_sha256:options.malformed?"invalid":"a".repeat(64)}}};
 vi.stubGlobal("fetch",vi.fn((input:unknown,init?:RequestInit)=>{
  if(String(input).includes("/operations")){
   if(init?.method==="POST"){requests.push(JSON.parse(typeof init.body==="string"?init.body:"{}"));change={...change,status:"EXECUTED",revision:2};return Promise.resolve(Response.json(change));}
   return Promise.resolve(Response.json({...operationPage,changes:[change]}));
  }
  return Promise.resolve(Response.json(session));
 }));
 render(<QueryClientProvider client={new QueryClient({defaultOptions:{queries:{retry:false}}})}><MemoryRouter initialEntries={["/operations"]}><App/></MemoryRouter></QueryClientProvider>);
 return requests;
}

describe("advertising geographic revenue",()=>{
 it("pages approved history and exact immutable postal sources",async()=>{
  const{urls}=start();await screen.findByText("The latest allocation matches current settlement evidence.",{exact:false});
  await userEvent.click(screen.getByRole("button",{name:"Review postal sources for revision 1"}));
  expect(await screen.findByText(source)).toBeVisible();expect(screen.getByRole("rowheader",{name:"600001"})).toBeVisible();
  await userEvent.click(screen.getByRole("button",{name:"More postal sources"}));expect(await screen.findByRole("rowheader",{name:"600051"})).toBeVisible();
  expect(urls.some(url=>url.includes(`change_id=${allocation}`)&&url.includes("after_postal_code=600001"))).toBe(true);
  await userEvent.click(screen.getByRole("button",{name:"Older allocations"}));await waitFor(()=>{expect(screen.queryByText(source)).not.toBeInTheDocument();});
  expect(urls.some(url=>url.includes(`before_change_id=${allocation}`))).toBe(true);
 });
 it("submits only the reviewed evidence reference and current revision",async()=>{
  const{requests,pending}=start();await fill();await userEvent.click(screen.getByRole("button",{name:"Request geographic allocation approval"}));
  await screen.findByText(/Allocation requested/);expect(requests).toHaveLength(1);
  expect(JSON.parse(requests[0]?.body??"{}")).toMatchObject({domain:"POLICY",action:geographicAllocationAction,target_id:original,payload:{allocation_reference:"verified-postal-allocation",expected_revision:1}});
  expect(JSON.stringify(JSON.parse(requests[0]?.body??"{}"))).not.toMatch(/amount_minor|postal_code|source_id|binding_sha256/);expect(pending).toHaveBeenLastCalledWith(false);
 });
 it("replays the exact original proposal after losing its response",async()=>{
  const{requests,pending}=start({loseResponse:true});await fill();await userEvent.click(screen.getByRole("button",{name:"Request geographic allocation approval"}));
  await screen.findByRole("alert");expect(screen.getByLabelText("Geographic allocation evidence reference")).toBeDisabled();expect(pending).toHaveBeenLastCalledWith(true);
  await userEvent.click(screen.getByRole("button",{name:"Retry original allocation request"}));await screen.findByText(/Allocation requested/);
  expect(requests).toHaveLength(2);expect(requests[0]).toEqual(requests[1]);expect(pending).toHaveBeenLastCalledWith(false);
 });
 it("keeps a mismatched acknowledgement unresolved until exact recovery",async()=>{
  const{requests,pending}=start({mismatch:true});await fill();await userEvent.click(screen.getByRole("button",{name:"Request geographic allocation approval"}));
  expect(await screen.findByRole("alert")).toHaveTextContent("could not be matched");expect(pending).toHaveBeenLastCalledWith(true);
  await userEvent.click(screen.getByRole("button",{name:"Retry original allocation request"}));await screen.findByText(/Allocation requested/);expect(requests[0]).toEqual(requests[1]);
 });
 it("retains history while new allocation requests are disabled",async()=>{
  start({page:{...current,configured:false}});await screen.findByRole("table",{name:"Geographic allocation history"});expect(screen.queryByRole("form")).not.toBeInTheDocument();expect(screen.getByText(/New geographic allocation requests are unavailable/)).toBeVisible();
 });
 it("requires publish permission and fresh MFA",async()=>{
  start({session:{...adminSession,permissions:[{section:"PROGRAM_SETUP",action:"READ",allowed:true}],assurance:{...adminSession.assurance,fresh_auth:false}}});await screen.findByRole("form");expect(screen.getByRole("button",{name:"Request geographic allocation approval"})).toBeDisabled();
 });
 it("does not present an authority outage as empty geographic revenue",async()=>{
  start({outage:true});expect(await screen.findByRole("alert")).toHaveTextContent("could not be verified");expect(screen.queryByText("No approved geographic allocations.")).not.toBeInTheDocument();expect(screen.queryByRole("form")).not.toBeInTheDocument();
 });
 it("formats currency minor units without floating point loss",()=>{
  expect(displayGeographicMoney("9007199254740991","INR")).toContain("90,071,992,547,409.91");expect(displayGeographicMoney("123","JPY")).toContain("123");
 });
 it("shows reviewed geographic evidence to the independent approver",async()=>{
  const requests=startApproval();await userEvent.click(await screen.findByText("Review",{exact:true}));
  expect(screen.getByText("verified-postal-allocation")).toBeVisible();expect(screen.getByText("Reviewed allocation revision 1")).toBeVisible();
  await userEvent.click(screen.getByRole("button",{name:"Approve"}));await waitFor(()=>{expect(requests).toEqual([{expected_revision:1}]);});
 });
 it("does not allow approval of malformed geographic evidence",async()=>{
  startApproval({malformed:true});await userEvent.click(await screen.findByText("Review",{exact:true}));expect(screen.getByRole("alert")).toHaveTextContent("could not be verified");expect(screen.getByRole("button",{name:"Approve"})).toBeDisabled();
 });
 it("requires current publication authority to reveal approval evidence",async()=>{
  startApproval({session:{...adminSession,permissions:[{section:"PROGRAM_SETUP",action:"READ",allowed:true}]}});await userEvent.click(await screen.findByText("Review",{exact:true}));expect(screen.queryByText("verified-postal-allocation")).not.toBeInTheDocument();expect(screen.getByRole("button",{name:"Approve"})).toBeDisabled();
 });
 it("keeps geographic requests subject to independent approval",async()=>{
  startApproval({self:true});expect(await screen.findByText("Awaiting another administrator")).toBeVisible();expect(screen.queryByRole("button",{name:"Approve"})).not.toBeInTheDocument();
 });
});
