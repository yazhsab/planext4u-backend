import {useId,useRef,useState} from "react";
import {useQuery,useQueryClient} from "@tanstack/react-query";
import {Link} from "react-router";
import {APIError,submitOperation,type AdminSession,type AdminOperationInput} from "../api/client";
import {advertisingCashReferencePattern} from "../api/advertising";
import {advertisingFeeTaxAction,advertisingFeeTaxOperationEvidence,getAdvertisingFeeTax,getAdvertisingFeeTaxCharges,type AdvertisingFeeTaxPage,type AdvertisingFeeTaxReceipt} from "../api/advertising-fee-tax";
import {Button} from "../components/button";
import {allows,field} from "../components/governed-form";
import {franchiseMoney} from "./franchise-money";
import {indiaDateTime} from "../india";

export const feeTaxDateFormat=indiaDateTime;
const money=(v:string)=>franchiseMoney(BigInt(v));

export function AdvertisingFeeTax({session,original,onPending,blocked=false}:{session:AdminSession;original:string;onPending:(v:boolean)=>void;blocked?:boolean}){
 const title=useId(),[cursors,setCursors]=useState([""]),[selected,setSelected]=useState(""),[pending,setPending]=useState(false);
 const before=cursors.at(-1)??"",readable=session.selected_country==="IN"&&allows(session,"PROGRAM_SETUP","READ");
 const query=useQuery({queryKey:["admin","advertising","fee-tax",session.subject_id,session.selected_country,original,before],queryFn:({signal})=>getAdvertisingFeeTax(original,before,signal),enabled:readable,retry:false});
 const current=query.isError?undefined:query.data,next=current?.next_before_change_id,active=current?.items.find(x=>x.change_id===selected);
 if(!readable)return <p>Fee and tax review is restricted for this role.</p>;
 return <section className="management-section" aria-labelledby={title}>
  <div className="section-heading"><div><h3 id={title}>Source fees and taxes</h3><p>Review charges already withheld from this settlement. Recoverable tax is a separate asset. Additional franchise operating costs need their own approval.</p></div><Button variant="secondary" disabled={query.isFetching||pending||blocked} onClick={()=>{void query.refetch();}}>Refresh fee and tax history</Button></div>
  {query.isPending&&<p role="status">Loading approved fees and taxes…</p>}
  {query.isError&&<p role="alert">Fee and tax history could not be verified. Refresh to check again.</p>}
  {current&&<><p>Approved fee/tax revision: <strong>{current.current_revision}</strong>. A new revision requires fresh geographic evidence and franchise cost review.</p>
   {current.items.length?<ol className="zero-cash-list">{current.items.map(item=><li key={item.change_id}><details open={item.change_id===current.current_change_id}>
    <summary>Revision {item.revision} · {item.change_id===current.current_change_id?"Current approved statement":"Historical statement"} · {money(item.cash_amount_minor)} settled cash</summary>
    <dl><div><dt>Gross before source charges</dt><dd>{money(item.gross_amount_minor)}</dd></div><div><dt>Actual settled cash</dt><dd>{money(item.cash_amount_minor)}</dd></div><div><dt>Recovered prior corrections</dt><dd>{money(String(BigInt(item.original_accounting_minor)-BigInt(item.cash_amount_minor)))}</dd></div>
     <div><dt>Fee expense</dt><dd>{money(item.fee_expense_minor)}</dd></div><div><dt>Tax expense</dt><dd>{money(item.tax_expense_minor)}</dd></div><div><dt>Recoverable tax asset</dt><dd>{money(item.tax_receivable_minor)}</dd></div>
     <div><dt>Statement finalized</dt><dd><time dateTime={item.statement_finalized_at}>{feeTaxDateFormat.format(new Date(item.statement_finalized_at))}</time></dd></div><div><dt>Independently confirmed</dt><dd><time dateTime={item.confirmed_at}>{feeTaxDateFormat.format(new Date(item.confirmed_at))}</time></dd></div>
     <div className="zero-cash-reference"><dt>Approval record</dt><dd><code>{item.change_id}</code></dd></div></dl>
    <Button variant="secondary" disabled={pending||blocked} aria-expanded={selected===item.change_id} onClick={()=>{setSelected(selected===item.change_id?"":item.change_id);}}>Review charges for revision {item.revision}</Button>
   </details></li>)}</ol>:<p>No approved fee or tax statements for this settlement.</p>}
   {(before||next)&&<div className="pagination"><Button variant="secondary" disabled={!before||pending||blocked||query.isFetching} onClick={()=>{setSelected("");setCursors(v=>v.slice(0,-1));}}>Newer fee statements</Button><Button variant="secondary" disabled={!next||cursors.includes(next)||pending||blocked||query.isFetching} onClick={()=>{if(next){setSelected("");setCursors(v=>[...v,next]);}}}>Older fee statements</Button></div>}
  </>}
  {active&&<Charges key={`${session.subject_id}:${session.selected_country}:${active.change_id}`} receipt={active} session={session}/>}
  <FeeTaxForm session={session} original={original} current={current} blocked={blocked} onPending={value=>{setPending(value);onPending(value);}}/>
 </section>;
}

function Charges({receipt,session}:{receipt:AdvertisingFeeTaxReceipt;session:AdminSession}){
 const query=useQuery({queryKey:["admin","advertising","fee-tax-charges",session.subject_id,session.selected_country,receipt.change_id],queryFn:({signal})=>getAdvertisingFeeTaxCharges(receipt.change_id,signal),retry:false});
 const verified=(()=>{if(query.isError||!query.data)return undefined;let fee=0n,tax=0n,asset=0n;for(const item of query.data.items){if(item.kind==="FEE")fee+=BigInt(item.amount_minor);else if(item.treatment==="EXPENSE")tax+=BigInt(item.amount_minor);else asset+=BigInt(item.amount_minor);}return fee===BigInt(receipt.fee_expense_minor)&&tax===BigInt(receipt.tax_expense_minor)&&asset===BigInt(receipt.tax_receivable_minor)?query.data:undefined;})();
 return <section aria-label={`Charges for fee revision ${String(receipt.revision)}`}>
  <h4>Approved charges for revision {receipt.revision}</h4>
  {query.isPending&&<p role="status">Loading classified charges…</p>}
  {(query.isError||query.data&&!verified)&&<p role="alert">The charge breakdown could not be matched to this statement.</p>}
  {verified&&(verified.items.length?<ol className="zero-cash-list">{verified.items.map(item=><li key={item.id}><dl><div><dt>Classification</dt><dd>{item.kind==="FEE"?"Fee expense":item.treatment==="EXPENSE"?"Tax expense":"Recoverable tax asset"}</dd></div><div><dt>Amount</dt><dd>{money(item.amount_minor)}</dd></div>{item.tax_jurisdiction&&<div><dt>Tax document jurisdiction</dt><dd>{item.tax_jurisdiction}</dd></div>}<div><dt>Assessed</dt><dd><time dateTime={item.assessed_at}>{feeTaxDateFormat.format(new Date(item.assessed_at))}</time></dd></div><div className="zero-cash-reference"><dt>Evidence record</dt><dd><code>{item.document_id}</code></dd></div></dl></li>)}</ol>:<p>The complete approved statement confirms no source charges.</p>)}
 </section>;
}

function FeeTaxForm({session,original,current,onPending,blocked}:{session:AdminSession;original:string;current:AdvertisingFeeTaxPage|undefined;onPending:(v:boolean)=>void;blocked:boolean}){
 const cache=useQueryClient(),form=useRef<HTMLFormElement>(null),inFlight=useRef(false),[saved,setSaved]=useState<{input:AdminOperationInput;correlation:string}|null>(null),[busy,setBusy]=useState(false),[done,setDone]=useState(false),[error,setError]=useState("");
 const permitted=allows(session,"PROGRAM_SETUP","PUBLISH"),fresh=session.assurance.fresh_auth&&session.assurance.mfa_satisfied;
 const canSubmit=(current?.configured===true&&current.current_revision<10000||saved!==null)&&permitted&&fresh&&!busy&&!done&&!blocked;
 async function submit(data:FormData){
  if(!canSubmit||inFlight.current)return;let request=saved;
  if(!request){const statement=field(data,"statement_reference"),confirmation=field(data,"account_confirmation_reference"),reason=field(data,"reason");if(!current||current.current_revision>=10000||!advertisingCashReferencePattern.test(statement)||!advertisingCashReferencePattern.test(confirmation)||reason.length<8||reason.length>500){setError("Enter both opaque references and an approval reason.");return;}
   request={input:{domain:"POLICY",action:advertisingFeeTaxAction,target_id:original,reason,payload:{statement_reference:statement,account_confirmation_reference:confirmation,expected_revision:current.current_revision}},correlation:`admin-web-${crypto.randomUUID()}`};setSaved(request);onPending(true);
  }
  inFlight.current=true;setBusy(true);setError("");
  try{const change=await submitOperation(request.input,session.csrf_token,request.correlation),command=change.command,evidence=advertisingFeeTaxOperationEvidence.safeParse(command.payload);
   if(change.country!=="IN"||change.requested_by!==session.subject_id||change.risk!=="HIGH"||command.domain!=="POLICY"||command.action!==advertisingFeeTaxAction||command.target_id!==request.input.target_id||command.reason!==request.input.reason||command.correlation_id!==request.correlation||!evidence.success||!Object.entries(request.input.payload).every(([key,value])=>evidence.data[key as keyof typeof evidence.data]===value)){setError("The response could not be matched to the original fee request. Review Operations or retry the same request.");return;}
   setDone(true);onPending(false);void cache.invalidateQueries({queryKey:["admin","operations"]});
  }catch(caught){if(!saved&&caught instanceof APIError&&[400,401,403,404,409,422].includes(caught.status)){setSaved(null);onPending(false);setError("The fee request was rejected. Check the references, current revision and permissions.");}else setError("The request outcome could not be confirmed. Review Operations or retry the original fee request.");}
  finally{inFlight.current=false;setBusy(false);}
 }
 if(!current?.configured&&!saved)return null;
 return <form ref={form} className="franchise-form" aria-label="Request fee and tax approval" onSubmit={event=>{event.preventDefault();void submit(new FormData(event.currentTarget));}}>
  <h4>Request fee and tax approval</h4><p>A different authorized administrator must approve the complete source statement and independent confirmation. This records a disclosure and requires renewed geographic and cost review; it does not move money.</p>
  <p>Reviewed revision: {saved?String(saved.input.payload.expected_revision):current?.current_revision}. Source amounts and classifications come from the evidence authorities.</p>
  <fieldset disabled={!canSubmit||saved!==null}><legend>Independent evidence references</legend><label>Fee and tax statement reference<input name="statement_reference" required maxLength={128} autoComplete="off" spellCheck={false}/></label><label>Independent accounting confirmation reference<input name="account_confirmation_reference" required maxLength={128} autoComplete="off" spellCheck={false}/></label><label>Fee and tax approval reason<textarea name="reason" required minLength={8} maxLength={500}/></label></fieldset>
  {!done&&<Button type="submit" disabled={!canSubmit}>{busy?"Submitting…":saved?"Retry original fee request":"Request independent fee approval"}</Button>}
  {done&&<Button type="button" variant="secondary" disabled={!current?.configured||!permitted||!fresh||blocked} onClick={()=>{form.current?.reset();setSaved(null);setDone(false);setError("");}}>Start another fee review</Button>}
  {!permitted?<p>Your permissions allow viewing fee and tax history.</p>:!fresh&&<Link to="/login?reauth=mfa">Refresh MFA to request fee approval</Link>}
  {error&&<p role="alert">{error} {saved&&<Link to="/operations">Review privileged operations</Link>}</p>}
  {done&&<p role="status">Fee and tax review requested. A different administrator must approve it. <Link to="/operations">Review privileged operations</Link></p>}
 </form>;
}
