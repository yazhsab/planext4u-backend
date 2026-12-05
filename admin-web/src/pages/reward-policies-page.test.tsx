import {fireEvent,render,screen,waitFor,within} from "@testing-library/react";
import {QueryClient,QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter,Outlet,Route,Routes} from "react-router";
import {afterEach,describe,expect,it,vi} from "vitest";
import {type AdminOperationInput,type AdminSession} from "../api/client";
import {adminSession,operationPage} from "../test/fixtures";
import {RewardPoliciesPage} from "./reward-policies-page";

afterEach(()=>{vi.restoreAllMocks();vi.unstubAllGlobals();});
const registration={id:"10000000-0000-4000-8000-000000000001",revision:3,expected_revision:2,version:"approved-registration-v3",active:true,eligible_created_from:"2026-11-05T00:00:00Z",welcome_points:7,referral_sender_points:11,referral_recipient_points:5,welcome_expiry_seconds:86400,referral_expiry_seconds:172800,welcome_device_account_limit:1,require_distinct_referral_device:true,change_id:"approved-reward-change",published_at:"2026-11-05T00:00:00Z"};
const social={id:"20000000-0000-4000-8000-000000000001",revision:4,enabled:true,minimum_view_seconds:2,view_session_ttl_seconds:60,reward_expiry_seconds:86400,creator_daily_points_cap:30,telemetry_retention_days:7,rules:[{id:"30000000-0000-4000-8000-000000000001",source_kind:"POST",metric:"LIKE",unique_actor_threshold:3,points:9}]};
function start(options:{empty?:boolean;unavailable?:boolean;session?:AdminSession}={}) {
  const requests:AdminOperationInput[]=[];let fail=options.unavailable??false;
  const fetcher=vi.fn((input:unknown,init?:RequestInit)=>{
    if(init?.method==="POST") {if(typeof init.body!=="string")throw new Error("Missing operation JSON body");requests.push(JSON.parse(init.body) as AdminOperationInput);return Promise.resolve(Response.json(operationPage.changes[0]));}
    if(fail)return Promise.resolve(new Response("Unavailable",{status:503}));
    return Promise.resolve(Response.json(String(input).includes("registration-rewards")?{country:"IN",configured:!options.empty,...(options.empty?{}:{policy:registration}),snapshot_at:"2026-11-05T00:00:00Z"}:{country:"IN",policies:options.empty?[]:[social],pending_claims:2,waiting_budget_claims:1,applied_claims:8,rejected_claims:0}));
  });
  vi.stubGlobal("fetch",fetcher);
  render(<QueryClientProvider client={new QueryClient({defaultOptions:{queries:{retry:false}}})}><MemoryRouter><Routes><Route element={<Outlet context={options.session??adminSession}/>}><Route index element={<RewardPoliciesPage/>}/></Route></Routes></MemoryRouter></QueryClientProvider>);
  return {requests,fetcher,recover:()=>{fail=false;}};
}
function change(root:HTMLElement,label:string,value:string) {fireEvent.change(within(root).getByLabelText(label),{target:{value}});}
async function registrationForm() {return screen.findByRole("form",{name:"Publish registration reward policy"});}
async function creatorForm() {return screen.findByRole("form",{name:"Publish creator reward policy"});}
function reason(root:HTMLElement) {change(root,"Approval reason","Reviewed independent reward program policy");}
describe("governed reward authoring",()=>{
  it("leaves an unconfigured program disabled without inventing amounts",async()=>{
    start({empty:true});const f=await registrationForm();
    expect(within(f).getByLabelText("Welcome points")).toHaveValue(null);
    expect(within(f).getByLabelText("Enable registration and onboarding rewards")).not.toBeChecked();
    expect(screen.getByLabelText("Enable creator rewards")).not.toBeChecked();
  });
  it("submits registration changes with the original immutable cohort and current revision",async()=>{
    const {requests}=start();const f=await registrationForm();
    change(f,"New registration policy version","reviewed-registration-v4");change(f,"Welcome points","8");reason(f);fireEvent.submit(f);
    await waitFor(()=>{expect(requests).toHaveLength(1);});
    expect(requests[0]).toMatchObject({domain:"POLICY",action:"PUBLISH_REGISTRATION_REWARD_POLICY",payload:{expected_revision:3,eligible_created_from:registration.eligible_created_from,welcome_points:8,referral_sender_points:11,require_distinct_referral_device:true}});
    expect(requests[0]?.target_id).not.toBe(registration.id);
  });
  it.each([
    ["Referrer points","0","both referral amounts"],
    ["Welcome expiry (seconds)","0","require an expiry"],
    ["Welcome accounts per device","0","device account limit"],
    ["Welcome points","-1","nonnegative"],
  ])("rejects invalid registration terms before requesting approval: %s",async(label,value,message)=>{
    const {requests}=start();const f=await registrationForm();change(f,"New registration policy version","reviewed-registration-v4");change(f,label,value);reason(f);fireEvent.submit(f);
    expect(within(f).getByRole("alert")).toHaveTextContent(message);expect(requests).toHaveLength(0);
  });
  it("does not recycle a published registration version",async()=>{
    const {requests}=start();const f=await registrationForm();change(f,"New registration policy version",registration.version);reason(f);fireEvent.submit(f);expect(within(f).getByRole("alert")).toHaveTextContent("new immutable");expect(requests).toHaveLength(0);
  });
  it("keeps published creator rule terms intact on a policy revision",async()=>{
    const {requests}=start();const f=await creatorForm();reason(f);fireEvent.submit(f);await waitFor(()=>{expect(requests).toHaveLength(1);});
    expect(requests[0]).toMatchObject({domain:"POLICY",action:"SET_SOCIAL_REWARD_POLICY",payload:{expected_revision:4,rules:social.rules,creator_daily_points_cap:30}});
    expect(within(f).queryByLabelText("Rule 1 points")).not.toBeInTheDocument();
  });
  it("requires an explicit subscriber conversion before publishing a subscriber rule",async()=>{
    const {requests}=start();const f=await creatorForm();fireEvent.click(within(f).getByRole("button",{name:"Add threshold rule"}));
    change(f,"Rule 2 source","CREATOR");change(f,"Rule 2 metric","SUBSCRIBER_CONVERSION");change(f,"Rule 2 distinct actor threshold","2");change(f,"Rule 2 points","10");reason(f);fireEvent.submit(f);
    expect(within(f).getByRole("alert")).toHaveTextContent("Explicitly approve accepted-follow");expect(requests).toHaveLength(0);
    change(f,"Subscriber conversion","ACCEPTED_FOLLOW");fireEvent.submit(f);await waitFor(()=>{expect(requests).toHaveLength(1);});expect(requests[0]).toMatchObject({payload:{subscriber_conversion:"ACCEPTED_FOLLOW"}});
  });
  it("prevents rules that exceed the explicit daily cap",async()=>{
    const {requests}=start();const f=await creatorForm();fireEvent.click(within(f).getByRole("button",{name:"Add threshold rule"}));change(f,"Rule 2 distinct actor threshold","1");change(f,"Rule 2 points","31");reason(f);fireEvent.submit(f);expect(within(f).getByRole("alert")).toHaveTextContent("within the daily cap");expect(requests).toHaveLength(0);
  });
  it("can pause a creator program without rewriting a published rule",async()=>{
    const {requests}=start();const f=await creatorForm();fireEvent.click(within(f).getByRole("button",{name:"Remove rule 1"}));reason(f);fireEvent.submit(f);expect(within(f).getByRole("alert")).toHaveTextContent("Add an approved rule");fireEvent.click(within(f).getByLabelText("Enable creator rewards"));fireEvent.submit(f);await waitFor(()=>{expect(requests).toHaveLength(1);});expect(requests[0]).toMatchObject({payload:{enabled:false,rules:[]}});
  });
  it("requires fresh MFA and publication permission",async()=>{
    const {requests}=start({session:{...adminSession,permissions:[{section:"PROGRAM_SETUP",action:"READ",allowed:true}]}});const f=await registrationForm();expect(within(f).getByRole("button",{name:"Request independent approval"})).toBeDisabled();expect(requests).toHaveLength(0);
  });
  it("does not fetch policies for an unauthorized role",()=>{
    const {fetcher}=start({session:{...adminSession,capabilities:[]}});expect(screen.getByText("Access restricted")).toBeInTheDocument();expect(fetcher).not.toHaveBeenCalled();
  });
  it("recovers current authority after a source outage",async()=>{
    const {recover}=start({unavailable:true});await screen.findByText("Reward policies unavailable");recover();fireEvent.click(screen.getByRole("button",{name:"Try again"}));await registrationForm();fireEvent.click(screen.getByRole("button",{name:"Refresh"}));expect(screen.getByText("Reward programs")).toBeInTheDocument();
  });
});
