import {useState} from "react";
import {useQuery} from "@tanstack/react-query";
import {Link,useOutletContext} from "react-router";
import {LockKeyhole,RefreshCw,Users} from "lucide-react";
import {type AdminSession} from "../api/client";
import {getParticipants,getParticipantHistory,type ParticipantWorkspace} from "../api/participants";
import {canReadVendorBankReplacement} from "../api/vendor-bank-replacement";
import {Button} from "../components/button";
import {StatePanel} from "../components/state-panel";
import {field,GovernedForm} from "../components/governed-form";

function readable(value:string):string{return value.toLowerCase().split("_").map(v=>(v[0]?.toUpperCase()??"")+v.slice(1)).join(" ");}
export function ParticipantsPage(){
 const session=useOutletContext<AdminSession>();
 return <ParticipantCountry key={session.selected_country} session={session}/>;
}
function ParticipantCountry({session}:{session:AdminSession}){
 const [cursors,setCursors]=useState([""]),[history,setHistory]=useState("");const cursor=cursors[cursors.length-1]??"",allowed=session.capabilities.includes("admin.policy.manage");
 const query=useQuery({queryKey:["participants",session.selected_country,cursor],queryFn:({signal})=>getParticipants(cursor,signal),enabled:allowed});
 if(!allowed)return <StatePanel icon={LockKeyhole} title="Access restricted" message="Participant records are not available for your role."/>;
 if(query.isPending)return <StatePanel icon={Users} title="Loading participants" message="Restoring participant roles and operational status."/>;
 if(query.isError)return <StatePanel icon={Users} title="Participants unavailable" message="The latest participant records could not be loaded." actionLabel="Try again" onAction={()=>{void query.refetch();}}/>;
 const view=query.data;
 return <div className="page-stack management-workspace"><header className="page-header"><div><p className="eyebrow">Partner hub</p><h1>Participants</h1><p className="page-intro">Verified people, clear responsibilities and controlled operational access.</p>{canReadVendorBankReplacement(session)&&<Link to="/vendor-bank-replacements">Review vendor bank replacements</Link>}</div><Button variant="secondary" onClick={()=>{void query.refetch();}}><RefreshCw size={16}/> Refresh</Button></header>
  <section className="panel"><h2>Operational participants</h2><p>Online participants can receive new work, commissions and system notifications. Registered participants await verification. Job roles remain separate from administrator access.</p>{view.items.length===0?<p className="empty-copy">No managed participants on this page. Existing active accounts keep their prior operational status until enrolled.</p>:<div className="table-scroll"><table className="reports-table"><thead><tr><th>Participant</th><th>Job roles</th><th>Status</th><th>Joined</th><th>History</th></tr></thead><tbody>{view.items.map(p=><tr key={p.identity_id}><td>{p.identity_id}</td><td>{p.roles.map(readable).join(", ")}<br/><small>Primary: {readable(p.primary_role)}</small></td><td>{readable(p.status)}{p.status==="ONLINE"&&!p.operational_allowed?" · Account unavailable":""}</td><td>{new Date(p.joined_at).toLocaleDateString()}</td><td><Button variant="quiet" aria-label={`View history for ${p.identity_id}`} onClick={()=>{setHistory(p.identity_id);}}>View history</Button></td></tr>)}</tbody></table></div>}
   <div className="pagination"><Button variant="secondary" disabled={cursors.length===1} onClick={()=>{setCursors(c=>c.slice(0,-1));}}>Previous participants</Button><Button variant="secondary" disabled={!view.next_cursor} onClick={()=>{if(view.next_cursor)setCursors(c=>[...c,view.next_cursor??""]);}}>Next participants</Button></div>
  </section>
  {history?<ParticipantHistory key={history} id={history} country={session.selected_country} onClose={()=>{setHistory("");}}/>:null}
  <section className="panel"><h2>Participant change</h2><p>Enrollment begins in Registered status. Moving Online requires a separate verified decision and approval by another authorized administrator.</p><ParticipantForm session={session} view={view}/></section>
 </div>;
}
function ParticipantHistory({id,country,onClose}:{id:string;country:string;onClose:()=>void}){
 const query=useQuery({queryKey:["participant-history",country,id],queryFn:({signal})=>getParticipantHistory(id,signal)});
 return <section className="panel"><div className="section-heading"><div><h2>Participant status history</h2><p>{id}</p></div><Button variant="quiet" onClick={onClose}>Close history</Button></div>{query.isPending?<p role="status">Loading status history…</p>:query.isError?<><p role="alert">Status history could not be loaded.</p><Button variant="secondary" onClick={()=>{void query.refetch();}}>Retry history</Button></>:<div className="table-scroll"><table className="reports-table"><thead><tr><th>Status</th><th>Effective</th><th>Verification evidence</th></tr></thead><tbody>{query.data.events.map(e=><tr key={e.revision}><td>{readable(e.status)}</td><td>{new Date(e.effective_at).toLocaleString()}</td><td>{e.verification_reference??"Not required"}</td></tr>)}</tbody></table></div>}</section>;
}
function ParticipantForm({session,view}:{session:AdminSession;view:ParticipantWorkspace}){
 const [action,setAction]=useState("REGISTER_PARTICIPANT"),[target,setTarget]=useState("");const selected=view.items.find(p=>p.identity_id===target),registering=action==="REGISTER_PARTICIPANT",statusChange=action==="SET_PARTICIPANT_STATUS";
 return <><label>Participant operation<select value={action} onChange={e=>{setAction(e.target.value);setTarget("");}}><option value="REGISTER_PARTICIPANT">Enroll a participant</option><option value="UPDATE_PARTICIPANT">Update participant roles and attributes</option><option value="SET_PARTICIPANT_STATUS">Change operational status</option></select></label>{!registering?<label>Participant to change<select value={target} onChange={e=>{setTarget(e.target.value);}}><option value="">Choose a participant from this page</option>{view.items.map(p=><option key={p.identity_id} value={p.identity_id}>{p.identity_id} · {readable(p.status)}</option>)}</select></label>:null}
 <GovernedForm key={`${action}:${target}:${String(selected?.revision??0)}`} session={session} label="Request a participant change" section="PARTNER_HUB" permission={registering?"CREATE":statusChange?"PUBLISH":"UPDATE"} build={data=>{
  const id=registering?field(data,"identity_id"):target;if(!id||!registering&&!selected)throw new Error("Choose a participant account.");
  const payload:Record<string,unknown>={identity_id:id,expected_revision:selected?.revision??0};
  if(statusChange){payload.status=field(data,"status");payload.verification_reference=field(data,"verification_reference");}
  else {
   const roles=data.getAll("roles").filter((r):r is string=>typeof r==="string"&&view.roles.includes(r)),primary=field(data,"primary_role");if(!roles.length||!roles.includes(primary))throw new Error("Select at least one job role and include the primary role.");
   payload.roles=roles;payload.primary_role=primary;payload.attributes=entries(data,"attribute",false);payload.metrics=entries(data,"metric",true);
  }
  return {domain:"POLICY",action,target_id:id,payload};
 }}>
  {registering?<label>Existing account reference<input name="identity_id" required maxLength={128}/></label>:null}
  {statusChange?<><label>New operational status<select name="status" required defaultValue="REGISTERED">{view.statuses.filter(s=>selected?.status!=="REJECTED"||s==="REGISTERED").map(s=><option key={s} value={s}>{readable(s)}</option>)}</select></label><label>Verified operational evidence reference<input name="verification_reference" maxLength={500}/></label><p>Online status requires verified evidence. A rejected application must return to Registered before a new verification decision.</p></>:<><fieldset className="role-checklist"><legend>Participant job roles</legend>{view.roles.map(r=><label key={r} className="checkbox-label"><input type="checkbox" name="roles" value={r} defaultChecked={selected?.roles.includes(r)??false}/>{readable(r)}</label>)}</fieldset><label>Primary job role<select name="primary_role" required defaultValue={selected?.primary_role??view.roles[0]}>{view.roles.map(r=><option key={r} value={r}>{readable(r)}</option>)}</select></label><AttributeFields key={`attributes:${target}`} title="Participant attributes" prefix="attribute" values={selected?.attributes??{}}/><AttributeFields key={`metrics:${target}`} title="Performance metrics" prefix="metric" values={selected?.metrics??{}} numeric/></>}
 </GovernedForm></>;
}
function entries(data:FormData,prefix:string,numeric:boolean):Record<string,string|number>{
 const keys=data.getAll(`${prefix}_key`),values=data.getAll(`${prefix}_value`),result:Record<string,string|number>={};
 for(let index=0;index<keys.length;index++){const rawKey=keys[index],rawValue=values[index],key=typeof rawKey==="string"?rawKey.trim():"",text=typeof rawValue==="string"?rawValue.trim():"";if(!key&&!text)continue;if(!key||Object.hasOwn(result,key))throw new Error("Attribute and metric names must be present and unique.");if(numeric){const n=Number(text);if(!/^-?\d+$/.test(text)||!Number.isSafeInteger(n))throw new Error("Performance metrics must be whole numbers within the supported range.");result[key]=n;}else result[key]=text;}
 return result;
}
function AttributeFields({title,prefix,values,numeric=false}:{title:string;prefix:string;values:Record<string,string|number>;numeric?:boolean}){
 const [rows,setRows]=useState(()=>Object.entries(values).map(([name,value],id)=>({id,name,value:String(value)}))),[next,setNext]=useState(rows.length);
 return <fieldset className="attribute-editor"><legend>{title}</legend>{rows.map(row=><div className="attribute-row" key={row.id}><label>{numeric?"Metric name":"Attribute name"}<input name={`${prefix}_key`} defaultValue={row.name} maxLength={64}/></label><label>{numeric?"Metric value":"Attribute value"}<input name={`${prefix}_value`} defaultValue={row.value} inputMode={numeric?"numeric":"text"} maxLength={numeric?20:500}/></label><Button type="button" variant="quiet" aria-label={`Remove ${prefix} ${String(row.id+1)}`} onClick={()=>{setRows(r=>r.filter(x=>x.id!==row.id));}}>Remove</Button></div>)}<Button type="button" variant="secondary" onClick={()=>{setRows(r=>[...r,{id:next,name:"",value:""}]);setNext(n=>n+1);}}>Add {numeric?"performance metric":"participant attribute"}</Button></fieldset>;
}
