import {useId,useRef,useState} from "react";
import {useQuery,useQueryClient} from "@tanstack/react-query";
import {Link} from "react-router";
import {APIError,submitOperation,type AdminSession,type AdminOperationInput} from "../api/client";
import {advertisingCashReferencePattern} from "../api/advertising";
import {displayGeographicMoney as money,getAdvertisingGeographicHistory,getAdvertisingGeographicSources,geographicAllocationAction,geographicAllocationEvidence,type AdvertisingGeographicPage} from "../api/advertising-geography";
import {Button} from "../components/button";
import {allows,field} from "../components/governed-form";
import {AdvertisingFeeTax,feeTaxDateFormat} from "./advertising-fee-tax";

export function AdvertisingGeographicRevenue({session,original,onPending}:{session:AdminSession;original:string;onPending:(value:boolean)=>void}){
 const title=useId();
 const [cursors,setCursors]=useState([""]),[selected,setSelected]=useState(""),[allocationPending,setPending]=useState(false),[feePending,setFeePending]=useState(false),[feesOpen,setFeesOpen]=useState(false);
 const pending=allocationPending||feePending;
 const before=cursors.at(-1)??"",readable=allows(session,"PROGRAM_SETUP","READ");
 const query=useQuery({queryKey:["admin","advertising","geography",session.subject_id,session.selected_country,original,before],queryFn:({signal})=>getAdvertisingGeographicHistory(original,before,signal),enabled:readable,retry:false});
 const current=query.isError?undefined:query.data,next=current?.next_before_change_id;
 const absent=query.error instanceof APIError&&query.error.status===404;
 const pendingChanged=(value:boolean)=>{setPending(value);onPending(value||feePending);};
 if(!readable)return <section className="management-section"><h3>Verified geographic revenue</h3><p>Geographic revenue access is restricted for this role.</p></section>;
 return <section className="management-section" aria-labelledby={title}>
  <div className="section-heading"><div><h3 id={title}>Verified geographic revenue</h3><p>Allocate advertising earnings to postal territories using independently verified settlement evidence. Estimates and app activity do not establish earnings.</p></div><Button variant="secondary" disabled={query.isFetching||pending} onClick={()=>{void query.refetch();}}>Refresh geographic revenue</Button></div>
  {query.isPending&&<p role="status">Loading geographic allocations…</p>}
  {absent&&<p role="status">Geographic revenue is unavailable for this receipt.</p>}
  {query.isError&&!absent&&<p role="alert">Geographic revenue could not be verified. Refresh to check again.</p>}
  {current&&<>
   <p>Net accounting earnings: <strong>{money(current.status.net_minor,current.status.currency)}</strong>. {current.status.revision===0?"Postal attribution is required before these earnings can fund franchise shares.":current.status.cash_current?"The latest allocation matches current settlement evidence.":"Settlement evidence changed after allocation. A new verified allocation is required."}</p>
   {!current.configured&&<p>New geographic allocation requests are unavailable in this country.</p>}
   {current.items.length?<div className="table-scroll" tabIndex={0} aria-label="Scrollable geographic allocation history"><table className="reports-table" aria-label="Geographic allocation history"><thead><tr><th>Revision</th><th>Net cash allocated</th><th>Postal territories</th><th>Status</th><th>Recorded</th><th>Review</th></tr></thead><tbody>{current.items.map(item=><tr key={item.change_id}><th scope="row">{item.revision}</th><td>{money(item.net_amount_minor,item.currency)}</td><td>{item.line_count}</td><td>{item.current?"Current":"Historical or requires review"}</td><td><time dateTime={item.recorded_at}>{feeTaxDateFormat.format(new Date(item.recorded_at))}</time></td><td><Button variant="secondary" disabled={pending} aria-expanded={selected===item.change_id} onClick={()=>{setSelected(selected===item.change_id?"":item.change_id);}}>Review postal sources for revision {item.revision}</Button></td></tr>)}</tbody></table></div>:<p>No approved geographic allocations.</p>}
   {(before||next)&&<div className="pagination"><Button variant="secondary" disabled={!before||query.isFetching||pending} onClick={()=>{setSelected("");setCursors(old=>old.slice(0,-1));}}>Newer allocations</Button><Button variant="secondary" disabled={!next||cursors.includes(next)||query.isFetching||pending} onClick={()=>{if(next){setSelected("");setCursors(old=>[...old,next]);}}}>Older allocations</Button></div>}
  </>}
  {selected&&current?.items.some(item=>item.change_id===selected)&&<GeographicSources key={`${session.subject_id}:${session.selected_country}:${original}:${selected}`} session={session} original={original} change={selected}/>}
  <AllocationForm key={`${session.subject_id}:${session.selected_country}:${original}`} session={session} original={original} current={current} onPending={pendingChanged} blocked={feePending}/>
  {session.selected_country==="IN"&&<><Button variant="secondary" disabled={pending} aria-expanded={feesOpen} onClick={()=>{setFeesOpen(v=>!v);}}>{feesOpen?"Hide source fees and taxes":"Review source fees and taxes"}</Button>
   {feesOpen&&<AdvertisingFeeTax key={`${session.subject_id}:${session.selected_country}:${original}:fees`} session={session} original={original} blocked={allocationPending} onPending={value=>{setFeePending(value);onPending(value||allocationPending);}}/>}</>}
 </section>;
}

function GeographicSources({session,original,change}:{session:AdminSession;original:string;change:string}){
 const [cursors,setCursors]=useState([""]),after=cursors.at(-1)??"";
 const query=useQuery({queryKey:["admin","advertising","geographic-sources",session.subject_id,session.selected_country,original,change,after],queryFn:({signal})=>getAdvertisingGeographicSources(original,change,after,signal),retry:false});
 const current=query.isError?undefined:query.data,next=current?.next_after_postal_code;
 return <section aria-label="Allocated postal sources"><h4>Postal earnings sources</h4><p>Use the source reference when requesting franchise cost approval. Each territory retains its reference through corrections.</p>
 {query.isPending&&<p role="status">Loading postal sources…</p>}{query.isError&&<p role="alert">Postal sources could not be verified.</p>}
 <Button variant="secondary" disabled={query.isFetching} onClick={()=>{void query.refetch();}}>Refresh postal sources</Button>
 {current&&<><div className="table-scroll" tabIndex={0} aria-label="Scrollable postal sources"><table className="reports-table" aria-label="Allocated postal earnings"><thead><tr><th>Postal code</th><th>Verified revenue</th><th>Franchise source reference</th></tr></thead><tbody>{current.items.map(item=><tr key={item.source_id}><th scope="row">{item.postal_code}</th><td>{money(item.amount_minor,item.currency)}</td><td><code>{item.source_id}</code></td></tr>)}</tbody></table></div>{(after||next)&&<div className="pagination"><Button variant="secondary" disabled={!after||query.isFetching} onClick={()=>{setCursors(old=>old.slice(0,-1));}}>Previous postal sources</Button><Button variant="secondary" disabled={!next||cursors.includes(next)||query.isFetching} onClick={()=>{if(next)setCursors(old=>[...old,next]);}}>More postal sources</Button></div>}</>}
 </section>;
}

function AllocationForm({session,original,current,onPending,blocked=false}:{session:AdminSession;original:string;current?:AdvertisingGeographicPage;onPending:(value:boolean)=>void;blocked?:boolean}){
 const cache=useQueryClient(),inFlight=useRef(false);
 const [saved,setSaved]=useState<{input:AdminOperationInput;correlation:string}|null>(null),[busy,setBusy]=useState(false),[done,setDone]=useState(false),[error,setError]=useState("");
 const permitted=allows(session,"PROGRAM_SETUP","PUBLISH"),fresh=session.assurance.fresh_auth&&session.assurance.mfa_satisfied;
 const canSubmit=(current?.configured===true||saved!==null)&&permitted&&fresh&&!busy&&!done&&!blocked;
 async function submit(data:FormData){
  if(!canSubmit||inFlight.current)return;
  let request=saved;setError("");
  if(!request){
   const reference=field(data,"allocation_reference"),reason=field(data,"reason");
   if(!current||!advertisingCashReferencePattern.test(reference)||reason.length<8||reason.length>500){setError("Enter the exact allocation evidence reference and an approval reason between 8 and 500 characters.");return;}
   request={input:{domain:"POLICY",action:geographicAllocationAction,target_id:original,reason,payload:{allocation_reference:reference,expected_revision:current.status.revision}},correlation:`admin-web-${crypto.randomUUID()}`};setSaved(request);onPending(true);
  }
  inFlight.current=true;setBusy(true);
  try{
   const change=await submitOperation(request.input,session.csrf_token,request.correlation),evidence=geographicAllocationEvidence.safeParse(change.command.payload).data;
   if(change.country!==session.selected_country||change.requested_by!==session.subject_id||change.risk!=="HIGH"||change.command.domain!=="POLICY"||change.command.action!==geographicAllocationAction||change.command.target_id!==original||change.command.correlation_id!==request.correlation||change.command.reason!==request.input.reason||!evidence||evidence.allocation_reference!==request.input.payload.allocation_reference||evidence.expected_revision!==request.input.payload.expected_revision){setError("The response could not be matched. Check Operations or retry the original allocation request.");return;}
   setDone(true);onPending(false);void cache.invalidateQueries({queryKey:["admin","operations"]});
  }catch(caught){
   if(!saved&&caught instanceof APIError&&[400,401,403,404,409,422].includes(caught.status)){setSaved(null);onPending(false);setError("The request was rejected. Refresh the allocation history and check your permissions and evidence reference.");}
   else setError("The request outcome could not be confirmed. Check Operations or retry the original allocation request.");
  }finally{inFlight.current=false;setBusy(false);}
 }
 if(!current?.configured&&!saved)return null;
 return <form className="franchise-form" aria-label="Request geographic revenue allocation" onSubmit={event=>{event.preventDefault();void submit(new FormData(event.currentTarget));}}>
 <h4>Request independent allocation approval</h4><p>The evidence authority supplies the postal amounts. Approval rechecks the original credit, all settled debits and the current allocation revision.</p>
 <fieldset disabled={!canSubmit||saved!==null}><legend>Verified geographic evidence</legend><label>Geographic allocation evidence reference<input name="allocation_reference" required maxLength={128} autoComplete="off" spellCheck={false}/></label><label>Geographic allocation approval reason<textarea name="reason" required minLength={8} maxLength={500}/></label></fieldset>
 <Button type="submit" disabled={!canSubmit}>{busy?"Submitting…":saved?"Retry original allocation request":"Request geographic allocation approval"}</Button>
 {!permitted?<p>Your permissions allow viewing allocation history.</p>:!fresh&&<Link to="/login?reauth=mfa">Refresh MFA to request allocation approval</Link>}
 {error&&<p role="alert">{error} {saved&&<Link to="/operations">Review privileged operations</Link>}</p>}
 {done&&<p role="status">Allocation requested. A different authorized administrator must approve it. <Link to="/operations">Review privileged operations</Link></p>}
 </form>;
}
