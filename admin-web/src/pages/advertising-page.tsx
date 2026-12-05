import {useRef,useState} from "react";
import {useQuery,useQueryClient} from "@tanstack/react-query";
import {useOutletContext} from "react-router";
import {Megaphone,LockKeyhole} from "lucide-react";
import {type AdminSession} from "../api/client";
import {advertisingScenario,bannerSlots,displayBasisPoints,displayMicros,getAdvertising,importAdvertising,type AdvertisingPolicy,type AdvertisingReport,type AdvertisingTerms} from "../api/advertising";
import {Button} from "../components/button";
import {StatePanel} from "../components/state-panel";
import {allows,field,GovernedForm,integerField} from "../components/governed-form";
import {AdvertisingCashReceipts} from "./advertising-cash-receipts";
import {AdvertisingSplitCredits} from "./advertising-split-credits";
import {AdvertisingZeroCash} from "./advertising-zero-cash";

export function AdvertisingPage(){const session=useOutletContext<AdminSession>();return <CountryAdvertising key={session.selected_country} session={session}/>;}
function CountryAdvertising({session}:{session:AdminSession}){
 const permitted=session.capabilities.includes("admin.policy.manage");
 const query=useQuery({queryKey:["advertising",session.selected_country],queryFn:({signal})=>getAdvertising(signal),enabled:permitted});
 const [selected,setSelected]=useState("");
 if(!permitted)return <StatePanel icon={LockKeyhole} title="Access restricted" message="Advertising settings are unavailable for your role."/>;
 if(query.isPending)return <StatePanel icon={Megaphone} title="Loading advertising" message="Checking the selected country’s approved placements and reports."/>;
 if(query.isError)return <StatePanel icon={Megaphone} title="Advertising unavailable" message="Current advertising authority could not be verified." actionLabel="Try again" onAction={()=>{void query.refetch();}}/>;
 const current=query.data.policies.find(p=>p.policy.id===selected)?.policy;
 return <div className="page-stack management-workspace advertising-workspace"><header className="page-header"><div><p className="eyebrow">Revenue operations</p><h1>Advertising</h1><p className="page-intro">Review collected cash, verify geographic earnings and manage approved placements.</p></div></header>
 <AdvertisingCashReceipts key={`${session.subject_id}:${session.selected_country}`} session={session}/>
 <AdvertisingSplitCredits key={`split:${session.subject_id}:${session.selected_country}`} session={session}/>
 <AdvertisingZeroCash key={`zero:${session.subject_id}:${session.selected_country}`} session={session}/>
 <p>Customer banners require an approved app and ad unit, current consent, and matching mobile app setup. New placements start disabled.</p>
 <section className="panel management-section"><h2>Approved placements · {session.selected_country}</h2>
 {!query.data.provider_configured&&<p role="status">Google report access is not configured. Historical estimates may still appear.</p>}
 {!query.data.diagnostics_configured&&<p>Anonymous SDK diagnostics are not configured.</p>}
 {query.data.policies.length===0?<p>No approved placements. No advertising setup has been invented.</p>:<ul>{query.data.policies.map(({policy,verification_state,verification_expires_at,last_error})=><li key={policy.id}><strong>{policy.terms.placement}</strong> · {policy.terms.platform} · {policy.terms.enabled?"Enabled policy":"Disabled policy"} · verification {verification_state.toLowerCase()}{verification_expires_at&&<> until <time>{new Date(verification_expires_at).toLocaleString()}</time></>}{last_error&&<span> · Verification refresh needs attention</span>}</li>)}</ul>}
 {query.data.policies_truncated&&<p>Only the first 100 placements are shown.</p>}
 <label>Placement to edit<select value={selected} onChange={e=>{setSelected(e.target.value);}}><option value="">New placement</option>{query.data.policies.map(({policy})=><option key={policy.id} value={policy.id}>{policy.terms.placement} · {policy.terms.platform}</option>)}</select></label>
 <PlacementForm key={current?`${current.id}:${String(current.revision)}`:"new"} session={session} current={current}/></section>
 <section className="panel management-section"><h2>Google-reported estimates</h2><p>Report state: {query.data.report_state.toLowerCase().replaceAll("_"," ")}. These are network estimates, never collected cash or payout authority. Reports for overlapping dates are not added together.</p>
 <ImportForm session={session} policies={query.data.policies.map(p=>p.policy)}/>
 {query.data.reports.length===0?<p>No provider report has been imported.</p>:query.data.reports.map(report=><ReportCard key={report.id} report={report}/>)}
 {query.data.imports.filter(i=>i.state!=="IMPORTED").map(item=><p key={item.command_id} role="status">Report request {item.state.toLowerCase()}{item.last_error?" · Source verification needs attention":""}. Original requests can be recovered without duplicating an observation.</p>)}
 {query.data.reports_truncated&&<p>The latest 50 observations are shown.</p>}</section>
 <section className="panel management-section"><h2>Anonymous SDK diagnostics</h2><p>Unverified callbacks by server UTC day; these counts do not prove human attention or earnings.</p>{query.data.diagnostics.length===0?<p>No retained diagnostics.</p>:<ul>{query.data.diagnostics.map(d=><li key={`${d.policy_id}:${String(d.policy_revision)}:${d.day}:${d.event_kind}`}>{d.day} UTC · revision {d.policy_revision} · {d.event_kind.toLowerCase().replaceAll("_"," ")} · {d.count}</li>)}</ul>}{query.data.diagnostics_truncated&&<p>Only the first 500 summaries are shown.</p>}</section>
 <ScenarioForm/>
 </div>;
}
function PlacementForm({session,current}:{session:AdminSession;current?:AdvertisingPolicy}){
 const [id]=useState(()=>current?.id??crypto.randomUUID());const values=current?.terms;
 return <GovernedForm session={session} section="PROGRAM_SETUP" permission="PUBLISH" label="Publish advertising placement" build={data=>{
   const text=(name:string)=>(typeof data.get(name)==="string"?(data.get(name) as string):"").trim();const enabled=data.has("enabled"),limit=integerField(data,"limit"),retention=integerField(data,"retention");
   if(limit<0||limit>1_000_000||retention<1||retention>30)throw new Error("Enter a daily diagnostic limit from 0 to 1,000,000 and retention from 1 to 30 days.");
   const publisher=text("publisher"),app=text("app"),unit=text("unit");if(enabled||publisher||app||unit){if(!/^pub-\d{16}$/.test(publisher)||!/^ca-app-pub-\d{16}~\d{10}$/.test(app)||!/^ca-app-pub-\d{16}\/\d{10}$/.test(unit)||app.slice(7,27)!==publisher||unit.slice(7,27)!==publisher)throw new Error("Use exact publisher, app and ad-unit IDs from the same AdMob account.");}
   const version=field(data,"advertising-version"),analytics=text("analytics-version");if(limit>0&&!analytics)throw new Error("Diagnostics need an explicit analytics consent policy version.");
   const payload:AdvertisingTerms={expected_revision:current?.revision??0,platform:current?.terms.platform??field(data,"platform") as "Android"|"iOS",application_scope:"CUSTOMER",placement:current?.terms.placement??field(data,"placement") as AdvertisingTerms["placement"],enabled,publisher_id:publisher,app_id:app,ad_unit_id:unit,format:publisher?"BANNER":"",currency:field(data,"currency"),reporting_time_zone:field(data,"zone"),advertising_consent_policy_version:version,analytics_consent_policy_version:analytics,diagnostic_daily_limit:limit,diagnostic_retention_days:retention};
   return {domain:"POLICY",action:"PUBLISH_AD_PLACEMENT",target_id:id,payload};
 }}>
 <label>Banner location<select name="placement" disabled={!!current} defaultValue={values?.placement??"HOME_BANNER"}>{bannerSlots.map(slot=><option key={slot}>{slot}</option>)}</select></label>
 <label>Mobile platform<select name="platform" disabled={!!current} defaultValue={values?.platform??"Android"}><option>Android</option><option>iOS</option></select></label>
 <label>Publisher ID<input name="publisher" defaultValue={values?.publisher_id??""} maxLength={32}/></label><label>AdMob app ID<input name="app" defaultValue={values?.app_id??""} maxLength={64}/></label><label>Banner ad-unit ID<input name="unit" defaultValue={values?.ad_unit_id??""} maxLength={64}/></label>
 <label>Account reporting currency<input name="currency" required pattern="[A-Z]{3}" maxLength={3} defaultValue={values?.currency??""}/></label><label>Account reporting time zone<input name="zone" required maxLength={128} defaultValue={values?.reporting_time_zone??""} placeholder="Exact IANA time zone from the account"/></label>
 <label>Advertising consent policy version<input name="advertising-version" required maxLength={64} defaultValue={values?.advertising_consent_policy_version??""}/></label><label>Analytics consent policy version<input name="analytics-version" maxLength={64} defaultValue={values?.analytics_consent_policy_version??""}/></label>
 <label>Daily anonymous diagnostic limit<input name="limit" type="number" step="1" required min="0" max="1000000" defaultValue={values?.diagnostic_daily_limit??""}/></label><label>Diagnostic retention days<input name="retention" type="number" step="1" required min="1" max="30" defaultValue={values?.diagnostic_retention_days??""}/></label>
 <label className="checkbox-label"><input name="enabled" type="checkbox" defaultChecked={values?.enabled??false}/>Enable this banner policy</label><p>Enabling verifies the exact approved AdMob app and banner unit. Pausing a policy remains available if the provider is unavailable.</p>
 </GovernedForm>;
}
function ReportCard({report}: {report: AdvertisingReport}) {
 const rates = report.complete && report.warning_types.length === 0 && report.impressions !== "0" ? report.performance : undefined;
 return <article className="stat-card">
  <h3>{report.request.platform} · {report.request.start_date}–{report.request.end_date}</h3>
  <p>{displayMicros(report.estimated_earnings_micros, report.request.currency)} estimated</p>
  <p>{report.impressions} impressions · {report.clicks} clicks · {report.reporting_time_zone}</p>
  {rates && <dl>
   <dt>Reported impression CTR</dt><dd>{displayBasisPoints(rates.impression_ctr_basis_points)}</dd>
   <dt>Estimated eCPM</dt><dd>{displayMicros(rates.estimated_ecpm_micros, report.request.currency)}</dd>
  </dl>}
  {report.complete && report.impressions === "0" && <p>Performance rates require reported impressions.</p>}
  <p>Observed {new Date(report.retrieved_at).toLocaleString()}{report.supersedes_batch_id ? " · updates an earlier observation for this exact scope and period" : ""}</p>
  {!report.complete && <p role="status">Incomplete or delayed: {report.warning_types.join(", ")}</p>}
  <details><summary>Evidence fingerprint</summary><code>{report.evidence_sha256}</code></details>
 </article>;
}
function ImportForm({session,policies}:{session:AdminSession;policies:AdvertisingPolicy[]}){
 const cache=useQueryClient(),inFlight=useRef(false);const [pending,setPending]=useState<{input:{policy_id:string;expected_revision:number;start_date:string;end_date:string};key:string}|null>(null),[busy,setBusy]=useState(false),[message,setMessage]=useState("");
 const allowed=allows(session,"PROGRAM_SETUP","PUBLISH")&&session.assurance.fresh_auth&&session.assurance.mfa_satisfied;
 async function submit(data:FormData){if(inFlight.current)return;inFlight.current=true;setBusy(true);setMessage("");try{let next=pending;if(!next){const policy=policies.find(p=>p.id===field(data,"policy"));if(!policy)throw new Error("Choose a published policy.");next={key:crypto.randomUUID(),input:{policy_id:policy.id,expected_revision:policy.revision,start_date:field(data,"start"),end_date:field(data,"end")}};setPending(next);}await importAdvertising(next.input,session.csrf_token,next.key);setPending(null);setMessage("Provider observation imported. Estimates remain separate from earned money.");await cache.invalidateQueries({queryKey:["advertising",session.selected_country]});}catch(e){setMessage(e instanceof Error?e.message:"The report outcome is uncertain. Retry the same original request.");}finally{inFlight.current=false;setBusy(false);}}
 return <form className="franchise-form" aria-label="Import Google estimate report" onSubmit={e=>{e.preventDefault();void submit(new FormData(e.currentTarget));}}><fieldset disabled={!allowed||busy||!!pending}><legend>Import a closed reporting period</legend><label>Approved placement<select name="policy" required>{policies.map(p=><option key={p.id} value={p.id}>{p.terms.placement} · {p.terms.platform} · revision {p.revision}</option>)}</select></label><label>Report start date<input name="start" type="date" required/></label><label>Report end date<input name="end" type="date" required/></label></fieldset><Button type="submit" disabled={!allowed||busy||policies.length===0}>{busy?"Checking provider…":pending?"Retry original report request":"Import provider estimate"}</Button>{!allowed&&<p>Current publication permission and fresh MFA are required to import.</p>}{message&&<p role="status">{message}</p>}</form>;
}
function ScenarioForm(){const [result,setResult]=useState<{combined_projection_micros:string;currency:string}|null>(null),[error,setError]=useState("");return <section className="panel management-section"><h2>Read-only advertising scenario</h2><p>Independent CPM and CPC assumptions for planning only. No report, wallet credit or payout is created.</p><form className="franchise-form" aria-label="Calculate advertising scenario" onSubmit={e=>{e.preventDefault();const data=new FormData(e.currentTarget),input=Object.fromEntries(Array.from(data,([k,v])=>[k,typeof v==="string"?v:""]));void advertisingScenario(input).then(value=>{setResult(value);setError("");}).catch(()=>{setError("The scenario could not be calculated. Check the inputs.");});}}>{[["impressions","Impressions"],["ad_events","Ad events"],["ctr_basis_points","CTR basis points (0–10,000)"],["ecpm_micros","eCPM in currency millionths"],["cpc_micros","CPC in currency millionths"]].map(([name,label])=><label key={name}>{label}<input name={name} type="number" min="0" step="1" required/></label>)}<label>Scenario currency<input name="currency" required pattern="[A-Z]{3}" maxLength={3}/></label><Button type="submit">Calculate scenario</Button></form>{result&&<p role="status">Planning projection: {displayMicros(result.combined_projection_micros,result.currency)}</p>}{error&&<p role="alert">{error}</p>}</section>;}
