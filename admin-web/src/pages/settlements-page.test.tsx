import {fireEvent,render,screen,within,waitFor} from "@testing-library/react";
import {QueryClient,QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter,Outlet,Route,Routes} from "react-router";
import {afterEach,describe,expect,it,vi} from "vitest";
import {type AdminOperationInput,type AdminSession} from "../api/client";
import {type SettlementPayout} from "../api/settlements";
import {adminSession,operationPage} from "../test/fixtures";
import {SettlementsPage} from "./settlements-page";
const id="10000000-0000-4000-8000-000000000001",account="10000000-0000-4000-8000-000000000002";
const payout:SettlementPayout={id,account_id:account,account_name:"Local verified vendor",application_role:"VENDOR",bank_reference:"hosted-bank-proof",revision:4,amount:{amount_minor:9007199254740991,currency:"INR"},status:"PENDING_REVIEW",entry_ids:["10000000-0000-4000-8000-000000000003"],verified_paid_minor:0,requires_reconciliation:false,can_cancel:true,can_retry:false,attempt_count:0,created_at:"2026-11-04T00:00:00Z",updated_at:"2026-11-04T00:00:00Z"};
afterEach(()=>{vi.restoreAllMocks();vi.unstubAllGlobals();});
function start(options:{session?:AdminSession;provider?:boolean;payout?:SettlementPayout;empty?:boolean;unavailable?:boolean}={}){
 const requests:AdminOperationInput[]=[],reads:string[]=[];let fail=options.unavailable??false;const p=options.payout??payout;
 vi.stubGlobal("fetch",vi.fn((input:unknown,init?:RequestInit)=>{if(init?.method==="POST"){if(typeof init.body!=="string")throw new Error("Missing operation body");requests.push(JSON.parse(init.body) as AdminOperationInput);return Promise.resolve(Response.json(operationPage.changes[0]));}const path=String(input);reads.push(path);return Promise.resolve(fail?new Response("unavailable",{status:503}):Response.json(path.includes("payouts?")?{items:options.empty?[]:[p],next_cursor:id,provider_configured:options.provider??true}:p));}));
 render(<QueryClientProvider client={new QueryClient({defaultOptions:{queries:{retry:false}}})}><MemoryRouter><Routes><Route element={<Outlet context={options.session??adminSession}/>}><Route index element={<SettlementsPage/>}/></Route></Routes></MemoryRouter></QueryClientProvider>);
 return {requests,reads,recover:()=>{fail=false;}};
}
async function review(){fireEvent.click(await screen.findByRole("button",{name:"Review payout #10000000"}));await screen.findByRole("heading",{name:"Payout #10000000"});}
async function submit(label:string){const form=screen.getByRole("form",{name:label});fireEvent.change(within(form).getByLabelText("Approval reason"),{target:{value:"Verified original source and bank receipt"}});fireEvent.submit(form);await screen.findByRole("status");}
describe("verified vendor and rider payouts",()=>{
 it("binds independent approval to the exact payout and revision",async()=>{const {requests}=start();await review();await submit("Approve verified payout");expect(requests[0]).toMatchObject({domain:"SETTLEMENT",action:"APPROVE_PAYOUT",target_id:id,payload:{payout_id:id,expected_revision:4}});expect(JSON.stringify(requests)).not.toMatch(/destination_reference|amount_minor|success/);expect(screen.queryByRole("button",{name:/mark.*paid/i})).not.toBeInTheDocument();});
 it("preserves exact supported minor units and shows verified paid separately",async()=>{start();await review();expect(screen.getAllByText(/409\.91$/)).toHaveLength(2);expect(screen.getAllByText("₹0.00")).toHaveLength(2);});
 it("keeps unknown transfers under review and offers status recheck",async()=>{const {requests}=start({payout:{...payout,status:"UNKNOWN",requires_reconciliation:true,can_cancel:false,can_retry:true}});await review();expect(screen.getByRole("alert")).toHaveTextContent("uncertain transfers stay reserved");await submit("Recheck transfer status");expect(requests[0]?.action).toBe("RETRY_PAYOUT");expect(screen.queryByRole("option",{name:/Cancel/})).not.toBeInTheDocument();});
 it("allows revision-bound cancellation before dispatch",async()=>{const {requests}=start();await review();fireEvent.change(screen.getByLabelText("Review action"),{target:{value:"CANCEL_PAYOUT"}});await submit("Cancel an undispatched payout");expect(requests[0]).toMatchObject({action:"CANCEL_PAYOUT",payload:{expected_revision:4}});});
 it("pauses approval and retry without a configured provider",async()=>{start({provider:false,payout:{...payout,status:"UNKNOWN",can_retry:true,can_cancel:false}});await review();expect(screen.getByRole("heading",{name:"Bank transfers are paused"})).toBeVisible();expect(screen.queryByRole("form")).not.toBeInTheDocument();});
 it("requires fresh MFA for administrative requests",async()=>{start({session:{...adminSession,assurance:{...adminSession.assurance,fresh_auth:false}}});await review();expect(screen.getByRole("button",{name:"Request independent approval"})).toBeDisabled();});
 it("respects live view-only permission cells",async()=>{start({session:{...adminSession,permissions:[{section:"INTEGRATION_HUB",action:"PUBLISH",allowed:false}]}});await review();expect(screen.getByRole("button",{name:"Request independent approval"})).toBeDisabled();});
 it("blocks administrative actions for the payee's own account",async()=>{start({session:{...adminSession,subject_id:account}});await review();expect(screen.getByText(/cannot request or approve.*own payout/)).toBeVisible();expect(screen.queryByRole("form")).not.toBeInTheDocument();});
 it("uses server pagination cursors",async()=>{const {reads}=start();fireEvent.click(await screen.findByRole("button",{name:"Next payouts"}));await waitFor(()=>{expect(reads.some(p=>p.includes(`cursor=${id}`))).toBe(true);});});
 it("recovers an unavailable workspace without inventing requests",async()=>{const state=start({unavailable:true,empty:true});await screen.findByRole("heading",{name:"Payouts unavailable"});state.recover();fireEvent.click(screen.getByRole("button",{name:"Try again"}));expect(await screen.findByText("No payout requests in this country.")).toBeVisible();expect(state.requests).toHaveLength(0);});
 it("does not read finance records without capability",async()=>{const {reads}=start({session:{...adminSession,capabilities:[]}});expect(await screen.findByRole("heading",{name:"Access restricted"})).toBeVisible();expect(reads).toHaveLength(0);});
});
