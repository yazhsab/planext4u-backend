import {useState} from "react";
import {fireEvent,render,screen,waitFor,within} from "@testing-library/react";
import {QueryClient,QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter,Outlet,Route,Routes} from "react-router";
import {afterEach,describe,expect,it,vi} from "vitest";
import {type AdminOperationInput,type AdminSession} from "../api/client";
import {type PromotionCampaign,type PromotionWorkspace} from "../api/promotions";
import {adminSession,operationPage} from "../test/fixtures";
import {PromotionsPage} from "./promotions-page";

afterEach(()=>{vi.restoreAllMocks();vi.unstubAllGlobals();});
const id="10000000-0000-4000-8000-000000000001";
const terms={code:"LOCAL10",title:"Local essentials",currency:"INR" as const,minimum_subtotal_minor:12345,discount_basis_points:1250,maximum_discount_minor:2000,starts_at:"2030-01-01T00:00:00.000456Z",ends_at:"2030-02-01T00:00:00.000456Z"};
const campaign:PromotionCampaign={id,revision:4,draft_revision:2,draft_fingerprint:"a".repeat(64),draft:terms,published:{campaign_id:id,revision:4,draft_revision:2,fingerprint:"b".repeat(64),terms},updated_at:"2026-11-05T00:00:00Z"};
type Options={view?:PromotionWorkspace;session?:AdminSession;unavailable?:boolean;legacy?:boolean;postFailure?:boolean;wrongReceipt?:boolean};
function start(options:Options={}) {
  const requests:AdminOperationInput[]=[];
  const state={unavailable:options.unavailable??false,view:options.view??{enabled:true,items:[campaign]}};
  let current=options.session??adminSession;
  let setSession:(session:AdminSession)=>void=()=>{throw new Error("Session host has not mounted");};
  const fetcher=vi.fn((input:unknown,init?:RequestInit)=>{
    if(init?.method==="POST") {
      if(typeof init.body!=="string")throw new Error("Missing operation body");
      const command=JSON.parse(init.body) as AdminOperationInput;requests.push(command);
      if(options.postFailure)return Promise.resolve(new Response("Unavailable",{status:503}));
      if(command.action==="UPSERT"){
        const previous=state.view.items.find(item=>item.id===command.target_id);
        const saved:PromotionCampaign={id:command.target_id,revision:(previous?.revision??0)+1,draft_revision:(previous?.draft_revision??0)+1,draft_fingerprint:"c".repeat(64),draft:command.payload.terms as PromotionCampaign["draft"],published:previous?.published,updated_at:"2026-11-05T00:00:00Z"};
        state.view={...state.view,items:[...state.view.items.filter(item=>item.id!==saved.id),saved]};
      }
      return Promise.resolve(Response.json({...operationPage.changes[0],country:options.wrongReceipt?"NG":current.selected_country,requested_by:current.subject_id,status:command.action==="UPSERT"?"EXECUTED":"PENDING_APPROVAL",risk:command.action==="UPSERT"?"STANDARD":"HIGH",command:{...command,correlation_id:"synthetic-promotion-request"}}));
    }
    if(options.legacy)return Promise.resolve(new Response("Not found",{status:404}));
    if(state.unavailable)return Promise.resolve(new Response("Unavailable",{status:503}));
    const path=new URL(String(input),"http://localhost").pathname;
    if (path === "/admin/api/v1/promotions/vendor-reviews") {
      return Promise.resolve(Response.json({items: [{
        id, vendor_id: "10000000-0000-4000-8000-000000000002", title: "Vendor launch",
        kind: "BOOST", budget: {amount_minor: 1000, currency: "INR"},
        status: "PENDING_REVIEW", revision: 2, starts_at: terms.starts_at,
        ends_at: terms.ends_at, submitted_at: terms.starts_at,
      }]}));
    }
    if(path.startsWith("/admin/api/v1/promotions/")){
      const selected=state.view.items.find(item=>item.id===path.split("/").at(-1));
      return Promise.resolve(selected?Response.json(selected):new Response("Not found",{status:404}));
    }
    const after=new URL(String(input),"http://localhost").searchParams.get("after");
    return Promise.resolve(Response.json(after?{enabled:true,items:[]}:state.view));
  });
  vi.stubGlobal("fetch",fetcher);
  function Host(){const [session,update]=useState(current);setSession=next=>{current=next;update(next);};return <Outlet context={session}/>;}
  render(<QueryClientProvider client={new QueryClient({defaultOptions:{queries:{retry:false}}})}><MemoryRouter><Routes><Route element={<Host/>}><Route index element={<PromotionsPage/>}/></Route></Routes></MemoryRouter></QueryClientProvider>);
  return {requests,fetcher,state,setSession:(session:AdminSession)=>{setSession(session);}};
}
function change(form:HTMLElement,label:string,value:string){fireEvent.change(within(form).getByLabelText(label),{target:{value}});}
async function review(){fireEvent.click(await screen.findByRole("button",{name:"Review campaign LOCAL10"}));return screen.findByRole("form",{name:"Save campaign draft"});}
async function create(){fireEvent.click(await screen.findByRole("button",{name:"New campaign"}));return screen.getByRole("form",{name:"Save campaign draft"});}
function fill(form:HTMLElement,currency="INR"){
  change(form,"Campaign title","Reviewed launch campaign");change(form,"Promotion code","local25");change(form,"Discount percentage","25.55");change(form,`Purchase minimum (${currency})`,"100.01");change(form,`Maximum discount (${currency})`,"0");change(form,"Starts at","2030-01-01T00:00");change(form,"Ends at","2030-02-01T00:00");change(form,"Change reason","Reviewed the exact campaign terms");
}

describe("governed promotion authoring",()=>{
  it("requests a vendor planning decision for the exact saved proposal", async () => {
    const {requests} = start();
    fireEvent.click(await screen.findByRole("button", {name: "Review vendor proposals"}));
    fireEvent.click(await screen.findByRole("button", {name: "Review vendor proposal Vendor launch"}));
    const form = screen.getByRole("form", {name: "Request decision for Vendor launch"});
    change(form, "Review decision", "approve");
    change(form, "Change reason", "Reviewed the vendor proposal for planning");
    fireEvent.submit(form);
    await waitFor(() => {
      expect(requests[0]).toMatchObject({
        domain: "CAMPAIGN", action: "APPROVE_VENDOR_PROMOTION_REVIEW", target_id: id,
        payload: {expected_revision: 2},
      });
    });
    expect(await screen.findByRole("link", {name: "Open independent approvals"})).toHaveAttribute("href", "/operations");
    expect(screen.getByText("Pending review")).toBeVisible();
  });
  it("separates current published terms from a later draft and compares draft revisions",async()=>{
    start();await screen.findByText("Published revision");expect(screen.getByText(/12.50% off/)).toBeVisible();expect(screen.getByText("₹123.45")).toBeVisible();expect(screen.getByText("₹20.00")).toBeVisible();expect(screen.queryByText("The working draft has changes awaiting publication.")).not.toBeInTheDocument();
  });
  it("marks a newer working draft without claiming it is the published offer",async()=>{
    start({view:{enabled:true,items:[{...campaign,draft_revision:3,draft:{...terms,code:"NEWCODE",title:"Unpublished revision"}}]}});await screen.findByText("The working draft has changes awaiting publication.");expect(screen.getByText("LOCAL10")).toBeVisible();expect(screen.getByText("NEWCODE")).toBeVisible();
  });
  it("leaves new financial terms empty until explicitly entered",async()=>{
    start({view:{enabled:true,items:[]}});const form=await create();for(const label of ["Discount percentage","Purchase minimum (INR)","Maximum discount (INR)","Starts at","Ends at"])expect(within(form).getByLabelText(label)).toHaveValue("");expect(screen.queryByRole("form",{name:"Request campaign publication"})).not.toBeInTheDocument();
  });
  it("saves exact minor units and basis points as a draft without claiming publication",async()=>{
    const {requests}=start({view:{enabled:true,items:[]}});const form=await create();fill(form);fireEvent.submit(form);await waitFor(()=>{expect(requests).toHaveLength(1);});expect(requests[0]).toMatchObject({domain:"CAMPAIGN",action:"UPSERT",payload:{expected_revision:0,terms:{code:"LOCAL25",currency:"INR",discount_basis_points:2555,minimum_subtotal_minor:10001,maximum_discount_minor:0}}});expect(requests[0]?.target_id).toMatch(/^[a-f0-9-]{36}$/);expect(await screen.findByText("Campaign draft saved")).toBeVisible();expect(screen.queryByText("Published revision")).not.toBeInTheDocument();
  });
  it("preserves sub-millisecond original deadlines when an unchanged input is browser-normalized",async()=>{
    const {requests}=start();const form=await review();change(form,"Change reason","Keep verified original campaign deadlines");fireEvent.submit(form);await waitFor(()=>{expect(requests[0]).toMatchObject({payload:{expected_revision:4,terms:{starts_at:terms.starts_at,ends_at:terms.ends_at}}});});
  });
  it("publishes only the saved revision and fingerprint, even with unsaved form edits",async()=>{
    const {requests}=start();const edit=await review();change(edit,"Campaign title","Unsaved campaign title");const form=screen.getByRole("form",{name:"Request campaign publication"});change(form,"Change reason","Reviewed saved exact publication revision");fireEvent.submit(form);await waitFor(()=>{expect(requests[0]).toMatchObject({action:"ACTIVATE",target_id:id,payload:{expected_revision:4,expected_draft_revision:2,draft_fingerprint:campaign.draft_fingerprint}});});expect(await screen.findByText("Approval requested")).toBeVisible();expect(requests[0]?.payload).not.toHaveProperty("terms");
  });
  it("requests a pause with exact current revision and independent approval",async()=>{
    const {requests}=start();await review();const form=screen.getByRole("form",{name:"Request campaign pause"});change(form,"Change reason","Pause future use pending campaign review");fireEvent.submit(form);await waitFor(()=>{expect(requests[0]).toMatchObject({action:"PAUSE",target_id:id,payload:{expected_revision:4}});});expect(await screen.findByText("Approval requested")).toBeVisible();
  });
  it("keeps a saved campaign code immutable and rejects a tampered edit before submission",async()=>{
    const {requests}=start();const form=await review();expect(within(form).getByLabelText("Promotion code")).toHaveAttribute("readonly");change(form,"Promotion code","CHANGED");change(form,"Change reason","Reviewed immutable campaign code");fireEvent.submit(form);expect(within(form).getByRole("alert")).toHaveTextContent("Create a new campaign");expect(requests).toHaveLength(0);
  });
  it.each([
    ["Promotion code","!!","3–32"],
    ["Campaign title","x","2–160"],
    ["Discount percentage","100.01","between 0 and 100"],
    ["Purchase minimum (INR)","1.001","two decimal places"],
    ["Maximum discount (INR)","90071992547409.92","too large"],
    ["Ends at","2029-01-01T00:00","after the start"],
    ["Change reason","short","8–500"],
  ])("rejects invalid financial authoring before any request: %s",async(label,value,message)=>{
    const {requests}=start({view:{enabled:true,items:[]}});const form=await create();fill(form);change(form,label,value);fireEvent.submit(form);expect(within(form).getByRole("alert")).toHaveTextContent(message);expect(requests).toHaveLength(0);
  });
  it("uses NGN terms in the Nigeria country context",async()=>{
    const {requests}=start({view:{enabled:true,items:[]},session:{...adminSession,selected_country:"NG",allowed_countries:["IN","NG"]}});const form=await create();fill(form,"NGN");fireEvent.submit(form);await waitFor(()=>{expect(requests[0]).toMatchObject({payload:{terms:{currency:"NGN",minimum_subtotal_minor:10001}}});});
  });
  it("does not submit or claim success after a server failure",async()=>{
    start({postFailure:true});const form=await review();change(form,"Change reason","Reviewed exact saved campaign revision");fireEvent.submit(form);expect(await within(form).findByRole("alert")).toBeVisible();expect(screen.queryByText("Campaign draft saved")).not.toBeInTheDocument();
  });
  it("rejects a response bound to the wrong country",async()=>{
    start({wrongReceipt:true});const form=await review();change(form,"Change reason","Reviewed exact saved campaign revision");fireEvent.submit(form);expect(await within(form).findByRole("alert")).toHaveTextContent("could not be matched");expect(screen.queryByText("Campaign draft saved")).not.toBeInTheDocument();
  });
  it("keeps typed authoring unavailable when publication is off",async()=>{
    const {requests}=start({view:{enabled:false,items:[]}});await screen.findByRole("heading",{name:"Campaign publication is off"});expect(screen.getByRole("button",{name:"New campaign"})).toBeDisabled();expect(screen.getByRole("link",{name:/Open privileged operations/})).toHaveAttribute("href","/operations");expect(requests).toHaveLength(0);
  });
  it("supports the legacy operations route when the governed endpoint is absent",async()=>{
    start({legacy:true});expect(await screen.findByRole("heading",{name:"Campaign publication is off"})).toBeVisible();expect(screen.queryByText("Campaigns unavailable")).not.toBeInTheDocument();
  });
  it("recovers an outage without replacing it with an invented empty campaign list",async()=>{
    const {state}=start({unavailable:true});await screen.findByText("Campaigns unavailable");expect(screen.queryByText("No campaign records on this page")).not.toBeInTheDocument();state.unavailable=false;fireEvent.click(screen.getByRole("button",{name:"Try again"}));expect(await screen.findByText("Published revision")).toBeVisible();fireEvent.click(screen.getByRole("button",{name:"Refresh campaigns"}));
  });
  it("does not fetch or mutate data for a denied role or unsupported country",()=>{
    const {fetcher}=start({session:{...adminSession,capabilities:[]}});expect(screen.getByText("Campaign access restricted")).toBeVisible();expect(fetcher).not.toHaveBeenCalled();
  });
  it("does not guess a currency for an unsupported country",()=>{
    const {fetcher}=start({session:{...adminSession,selected_country:"SG"}});expect(screen.getByText("Campaigns unavailable for this country")).toBeVisible();expect(fetcher).not.toHaveBeenCalled();
  });
  it("does not display or authorize foreign-currency campaign terms in the current country",async()=>{
    const {requests}=start({view:{enabled:true,items:[{...campaign,draft:{...terms,currency:"NGN"}}]}});await screen.findByText("Campaigns unavailable");expect(screen.queryByText("Published revision")).not.toBeInTheDocument();expect(requests).toHaveLength(0);
  });
  it("requires both draft permissions and fresh MFA",async()=>{
    start({session:{...adminSession,permissions:[{section:"COMMUNICATIONS",action:"READ",allowed:true}],assurance:{...adminSession.assurance,fresh_auth:false}}});const form=await review();expect(within(form).getByRole("button",{name:"Save draft"})).toBeDisabled();expect(within(form).getByText("Your permissions allow viewing this campaign.")).toBeVisible();
  });
  it("offers MFA refresh without allowing a stale-auth publication",async()=>{
    const {requests}=start({session:{...adminSession,assurance:{...adminSession.assurance,fresh_auth:false}}});await review();const form=screen.getByRole("form",{name:"Request campaign publication"});expect(within(form).getByRole("button",{name:"Request publication"})).toBeDisabled();expect(within(form).getByRole("link",{name:"Refresh MFA to request this change"})).toHaveAttribute("href","/login?reauth=mfa");fireEvent.submit(form);expect(requests).toHaveLength(0);
  });
  it("drops draft inputs across account and country changes",async()=>{
    const {setSession}=start({view:{enabled:true,items:[]}});const form=await create();fill(form);setSession({...adminSession,subject_id:"other-admin",selected_country:"NG",allowed_countries:["IN","NG"]});await waitFor(()=>{expect(screen.queryByRole("form",{name:"Save campaign draft"})).not.toBeInTheDocument();});const replacement=await create();expect(within(replacement).getByLabelText("Promotion code")).toHaveValue("");expect(within(replacement).getByLabelText("Purchase minimum (NGN)")).toHaveValue("");
  });
  it("pages without carrying the selected campaign into another page",async()=>{
    start({view:{enabled:true,items:[campaign],next_cursor:id}});await review();fireEvent.click(screen.getByRole("button",{name:"Next campaigns"}));expect(await screen.findByText("No campaign records on this page")).toBeVisible();expect(screen.queryByRole("form",{name:"Save campaign draft"})).not.toBeInTheDocument();fireEvent.click(screen.getByRole("button",{name:"Previous campaigns"}));expect(await screen.findByRole("button",{name:"Review campaign LOCAL10"})).toBeVisible();
  });
});
