import {useState} from "react";
import {useQuery} from "@tanstack/react-query";
import {Link,useOutletContext} from "react-router";
import {Landmark,LockKeyhole,RefreshCw} from "lucide-react";
import {type AdminSession} from "../api/client";
import {getSettlementPayout,getSettlementPayouts,type SettlementPayout} from "../api/settlements";
import {canReadVendorBankReplacement} from "../api/vendor-bank-replacement";
import {Button} from "../components/button";
import {StatePanel} from "../components/state-panel";
import {GovernedForm} from "../components/governed-form";
import {franchiseMoney} from "./franchise-money";

export function SettlementsPage(){const session=useOutletContext<AdminSession>();return <CountryPayouts key={session.selected_country} session={session}/>;}
function CountryPayouts({session}:{session:AdminSession}){
 const [cursors,setCursors]=useState([""]),[selected,setSelected]=useState("");const cursor=cursors.at(-1)??"",allowed=session.capabilities.includes("admin.settlement.manage");
 const query=useQuery({queryKey:["settlement-payouts",session.selected_country,cursor],queryFn:({signal})=>getSettlementPayouts(cursor,signal),enabled:allowed});
 if(!allowed)return <StatePanel icon={LockKeyhole} title="Access restricted" message="Vendor and rider payouts are not available for your role."/>;
 if(query.isPending)return <StatePanel icon={Landmark} title="Loading payouts" message="Checking reserved earnings and authenticated bank outcomes."/>;
 if(query.isError)return <StatePanel icon={Landmark} title="Payouts unavailable" message="Payout records could not be verified." actionLabel="Try again" onAction={()=>{void query.refetch();}}/>;
 return <div className="page-stack management-workspace"><header className="page-header"><div><p className="eyebrow">Integration hub</p><h1>Vendor and rider payouts</h1><p className="page-intro">Review earned funds, approved bank destinations and transfer reconciliation.</p>{canReadVendorBankReplacement(session)&&<Link to="/vendor-bank-replacements">Review vendor bank replacements</Link>}</div><Button variant="secondary" onClick={()=>{void query.refetch();}}><RefreshCw size={16}/>Refresh</Button></header>
 {!query.data.provider_configured?<section className="panel"><h2>Bank transfers are paused</h2><p>A verified transfer provider must be configured before payouts can be approved or retried. Existing earnings and reserved funds remain recorded.</p></section>:null}
 <section className="panel"><h2>Payout requests</h2><p>Requests reserve eligible earnings. A bank payment is complete only after an authenticated receipt for the approved amount and destination.</p><p><Link to="/settlements/supplier-policies">Manage food and service supplier agreements</Link> · <Link to="/settlements/delivery-policy">Manage warehouse dispatch and rider earnings</Link></p>{query.data.items.length?<div className="table-scroll"><table className="reports-table"><thead><tr><th>Payee</th><th>Requested</th><th>Bank verified paid</th><th>Status</th><th>Review</th></tr></thead><tbody>{query.data.items.map(p=><tr key={p.id}><td>{p.account_name??"Account under review"}<br/><small>{p.application_role??"Legacy record"} · {reference(p.id)}</small></td><td>{franchiseMoney(p.amount.amount_minor,p.amount.currency)}</td><td>{franchiseMoney(p.verified_paid_minor,p.amount.currency)}</td><td>{p.requires_reconciliation?"Review required":status(p.status)}</td><td><Button variant="quiet" onClick={()=>{setSelected(p.id);}} aria-label={`Review payout ${reference(p.id)}`}>Review</Button></td></tr>)}</tbody></table></div>:<p className="empty-copy">No payout requests in this country.</p>}
 <div className="pagination"><Button variant="secondary" disabled={cursors.length===1} onClick={()=>{setSelected("");setCursors(c=>c.slice(0,-1));}}>Previous payouts</Button><Button variant="secondary" disabled={!query.data.next_cursor} onClick={()=>{setSelected("");if(query.data.next_cursor)setCursors(c=>[...c,query.data.next_cursor??""]);}}>Next payouts</Button></div></section>
 {selected?<PayoutReview key={selected} id={selected} session={session} providerConfigured={query.data.provider_configured}/>:null}</div>;
}
function PayoutReview({id,session,providerConfigured}:{id:string;session:AdminSession;providerConfigured:boolean}){
 const query=useQuery({queryKey:["settlement-payout",session.selected_country,id],queryFn:({signal})=>getSettlementPayout(id,signal)});
 if(query.isPending)return <section className="panel" role="status">Loading payout details…</section>;
 if(query.isError)return <section className="panel"><p role="alert">The payout could not be verified.</p><Button variant="secondary" onClick={()=>{void query.refetch();}}>Retry details</Button></section>;
 const p=query.data,self=p.account_id===session.subject_id;
 return <section className="panel"><h2>Payout {reference(p.id)}</h2><p>{p.account_name??"Payee under review"} · {p.application_role??"Legacy record"}</p><dl><dt>Requested amount</dt><dd>{franchiseMoney(p.amount.amount_minor,p.amount.currency)}</dd><dt>Verified bank payment</dt><dd>{franchiseMoney(p.verified_paid_minor,p.amount.currency)}</dd><dt>Status</dt><dd>{status(p.status)}</dd><dt>Bank verification reference</dt><dd>{p.bank_reference??"Current hosted bank proof is unavailable"}</dd><dt>Source earnings</dt><dd>{p.entry_ids.length} ledger entries</dd><dt>Last updated</dt><dd>{new Date(p.updated_at).toLocaleString()}</dd></dl>
 {p.requires_reconciliation?<p role="alert">This payout requires reconciliation. Confirmed paid funds remain recorded while uncertain transfers stay reserved. Review provider receipts and source funding before requesting another payout.</p>:null}
 {self?<p>You cannot request or approve administrative changes to your own payout.</p>:<PayoutActions key={`${p.id}:${String(p.revision)}`} payout={p} session={session} providerConfigured={providerConfigured}/>}
 <details><summary>Full payout and payment references</summary><p>Payout: {p.id}</p><p>Payee: {p.account_id}</p><p>Provider: {p.provider_reference??"No authenticated provider reference"}</p><p>Settlement: {p.settlement_reference??"No authenticated settlement reference"}</p></details></section>;
}
function PayoutActions({payout:p,session,providerConfigured}:{payout:SettlementPayout;session:AdminSession;providerConfigured:boolean}){
 const actions=[...(providerConfigured&&p.status==="PENDING_REVIEW"?[{action:"APPROVE_PAYOUT",label:"Approve verified payout",permission:"PUBLISH"}]:[]),...(providerConfigured&&p.can_retry?[{action:"RETRY_PAYOUT",label:"Recheck transfer status",permission:"UPDATE"}]:[]),...(p.can_cancel?[{action:"CANCEL_PAYOUT",label:"Cancel an undispatched payout",permission:"DELETE"}]:[])];
 const [action,setAction]=useState(actions[0]?.action??"");const selected=actions.find(a=>a.action===action);
 if(!selected)return <p>No administrative payout action is available for the current verified state.</p>;
 return <><h3>Request an independent decision</h3><label>Review action<select value={action} onChange={e=>{setAction(e.target.value);}}>{actions.map(a=><option key={a.action} value={a.action}>{a.label}</option>)}</select></label><GovernedForm key={action} session={session} label={selected.label} section="INTEGRATION_HUB" permission={selected.permission} build={()=>({domain:"SETTLEMENT",action,target_id:p.id,payload:{payout_id:p.id,expected_revision:p.revision}})}><p>The accepted revision and exact payout are bound to this request. A different administrator must approve it in Operations.</p></GovernedForm></>;
}
function reference(id:string):string{return `#${id.slice(0,8).toUpperCase()}`;}
function status(value:string):string{const text=value.replaceAll("_"," ").toLowerCase();return text.charAt(0).toUpperCase()+text.slice(1);}
