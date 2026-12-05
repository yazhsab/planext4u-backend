import {useState} from "react";
import {useQuery} from "@tanstack/react-query";
import {useOutletContext} from "react-router";
import {LockKeyhole,RefreshCw,ShieldCheck} from "lucide-react";
import {type AdminSession} from "../api/client";
import {getAccess,type AccessWorkspace} from "../api/organization";
import {Button} from "../components/button";
import {StatePanel} from "../components/state-panel";
import {field,GovernedForm} from "../components/governed-form";

function label(value:string):string {return value.toLowerCase().split("_").map(x=>(x[0]?.toUpperCase()??"")+x.slice(1)).join(" ");}
export function AccessPage() {
  const session=useOutletContext<AdminSession>(),allowed=session.capabilities.includes("admin.access.manage");
  const query=useQuery({queryKey:["access",session.selected_country],queryFn:({signal})=>getAccess(signal),enabled:allowed});
  const [role,setRole]=useState("VIEWER");
  if(!allowed)return <StatePanel icon={LockKeyhole} title="Access restricted" message="Administrator access settings require a Super Admin account."/>;
  if(query.isPending)return <StatePanel icon={ShieldCheck} title="Loading access settings" message="Verifying the current permission matrix."/>;
  if(query.isError)return <StatePanel icon={ShieldCheck} title="Access settings unavailable" message="The latest permission policy could not be loaded." actionLabel="Try again" onAction={()=>{void query.refetch();}}/>;
  const view=query.data;
  return <div className="page-stack management-workspace"><header className="page-header"><div><p className="eyebrow">Settings</p><h1>Administrator access</h1><p className="page-intro">Control who can view, change and publish within each section.</p></div><Button variant="secondary" onClick={()=>{void query.refetch();}}><RefreshCw size={16}/> Refresh</Button></header>
    <section className="panel"><div className="section-heading"><div><h2>Permission matrix</h2><p>Eight administrative roles, nine sections and five actions. Viewer remains read only. Changes require fresh MFA and independent approval.</p></div><label>Role to inspect<select value={role} onChange={e=>{setRole(e.target.value);}}>{view.roles.map(r=><option key={r} value={r}>{label(r)}</option>)}</select></label></div>
      <div className="table-scroll"><table className="reports-table"><caption className="sr-only">{label(role)} permissions in {session.selected_country}</caption><thead><tr><th>Section</th>{view.actions.map(a=><th key={a}>{label(a)}</th>)}</tr></thead><tbody>{view.sections.map(s=><tr key={s}><th scope="row">{label(s)}</th>{view.actions.map(a=><td key={a}>{view.cells.find(c=>c.role===role&&c.section===s&&c.action===a)?.allowed?"Allowed":"Denied"}</td>)}</tr>)}</tbody></table></div>
      <PermissionForm key={`${session.selected_country}:${String(view.revision)}:${String(view.global_revision)}`} session={session} view={view}/>
    </section>
    <section className="panel"><h2>Administrator role assignments</h2><p>Assignments take effect on the next request, including existing sessions and pending approvals. Reporting titles and participant job roles grant no administrative access.</p>{view.bindings.length===0?<p className="empty-copy">No explicit administrator role assignments in this country.</p>:<div className="table-scroll"><table className="reports-table"><thead><tr><th>Administrator account</th><th>Roles</th><th>Revision</th><th>Updated</th></tr></thead><tbody>{view.bindings.map(b=><tr key={b.subject_id}><td>{b.subject_id}</td><td>{b.roles.length?b.roles.map(label).join(", "):"Revoked"}</td><td>{b.revision}</td><td>{new Date(b.updated_at).toLocaleString()}</td></tr>)}</tbody></table></div>}
      <BindingForm key={session.selected_country} session={session} view={view}/>
    </section>
  </div>;
}
function PermissionForm({session,view}:{session:AdminSession;view:AccessWorkspace}) {
  const [global,setGlobal]=useState(false),[role,setRole]=useState("VIEWER"),[action,setAction]=useState("READ");
  return <><h3>Request a permission change</h3><GovernedForm key={`${String(global)}:${role}:${action}`} session={session} label="Request a permission change" section="SETTINGS" permission="PUBLISH" build={data=>({domain:"POLICY",action:"SET_PERMISSION",target_id:global?"matrix:GLOBAL":`matrix:${session.selected_country}`,payload:{expected_revision:global?view.global_revision:view.revision,global,role,section:field(data,"section"),action,allowed:field(data,"allowed")==="ALLOW"}})}>
      <label>Permission scope<select value={global?"GLOBAL":"COUNTRY"} onChange={e=>{setGlobal(e.target.value==="GLOBAL");}}><option value="COUNTRY">{session.selected_country} only</option><option value="GLOBAL">Global default</option></select></label>
      <p>{global?"A global default applies in countries without a scoped override. Existing country overrides remain effective.":"A country override applies to this country’s administrative sessions."}</p>
      <label>Administrative role<select value={role} onChange={e=>{setRole(e.target.value);if(e.target.value==="VIEWER")setAction("READ");}}>{view.roles.map(r=><option key={r} value={r}>{label(r)}</option>)}</select></label>
      <label>Administrative section<select name="section">{view.sections.map(s=><option key={s} value={s}>{label(s)}</option>)}</select></label>
      <label>Permission action<select value={action} onChange={e=>{setAction(e.target.value);}}>{view.actions.filter(a=>role!=="VIEWER"||a==="READ").map(a=><option key={a} value={a}>{label(a)}</option>)}</select></label>
      <label>New permission<select name="allowed"><option value="DENY">Deny</option><option value="ALLOW">Allow</option></select></label>
    </GovernedForm></>;
}
function BindingForm({session,view}:{session:AdminSession;view:AccessWorkspace}) {
  const [subject,setSubject]=useState(""),[revoke,setRevoke]=useState(false);const binding=view.bindings.find(b=>b.subject_id===subject);
  return <><h3>Request a role assignment</h3><label>Administrator account reference<input value={subject} onChange={e=>{setSubject(e.target.value.trim());}} maxLength={128} list="administrator-accounts"/><datalist id="administrator-accounts">{view.bindings.filter(b=>b.subject_id!==session.subject_id).map(b=><option key={b.subject_id} value={b.subject_id}/>)}</datalist></label>
    <label>Assignment operation<select value={revoke?"REVOKE":"SET"} onChange={e=>{setRevoke(e.target.value==="REVOKE");}}><option value="SET">Set administrative roles</option><option value="REVOKE">Revoke administrative access</option></select></label>
    <GovernedForm key={`${subject}:${String(revoke)}:${String(binding?.revision??0)}`} session={session} label="Request an administrator role assignment" section="SETTINGS" permission="PUBLISH" build={data=>{
      if(!subject||subject===session.subject_id)throw new Error("Choose another administrator account. Self-assignment is not allowed.");
      const roles=revoke?[]:data.getAll("roles").filter((r):r is string=>typeof r==="string"&&view.roles.includes(r));if(!revoke&&!roles.length)throw new Error("Select at least one role, or choose revoke access.");
      return {domain:"POLICY",action:"SET_ADMIN_ROLES",target_id:subject,payload:{subject_id:subject,roles,expected_revision:binding?.revision??0}};
    }}>
      {!revoke?<fieldset className="role-checklist"><legend>Roles to assign</legend>{view.roles.map(r=><label className="checkbox-label" key={r}><input name="roles" type="checkbox" value={r} defaultChecked={binding?.roles.includes(r)??false}/>{label(r)}</label>)}</fieldset>:<p>Revocation removes administrative access in {session.selected_country}, including active sessions. This requires approval by another Super Admin.</p>}
    </GovernedForm></>;
}
