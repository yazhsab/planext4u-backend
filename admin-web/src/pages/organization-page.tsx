import {useState} from "react";
import {useQuery} from "@tanstack/react-query";
import {Link,useOutletContext} from "react-router";
import {Building2,LockKeyhole,RefreshCw,Users} from "lucide-react";
import {type AdminSession} from "../api/client";
import {getOrganization,type OrganizationWorkspace} from "../api/organization";
import {Button} from "../components/button";
import {StatePanel} from "../components/state-panel";
import {field,GovernedForm,integerField,coordinateField as coordinate} from "../components/governed-form";

const geographyActions=[['CREATE_GEOGRAPHY','Add geography'],['UPDATE_GEOGRAPHY','Update geography'],['REPARENT_GEOGRAPHY','Move geography']] as const;
const reportingActions=[['CREATE_REPORTING_NODE','Add reporting position'],['UPDATE_REPORTING_NODE','Update reporting position'],['REPARENT_REPORTING_NODE','Move reporting position']] as const;
export function OrganizationPage() {
  const session=useOutletContext<AdminSession>(),allowed=session.capabilities.includes("admin.country.manage");
  const query=useQuery({queryKey:["organization",session.selected_country],queryFn:({signal})=>getOrganization(signal),enabled:allowed});
  if(!allowed)return <StatePanel icon={LockKeyhole} title="Access restricted" message="Organization records are not available for your role."/>;
  if(query.isPending)return <StatePanel icon={Building2} title="Loading organization" message="Restoring geographic boundaries and reporting positions."/>;
  if(query.isError)return <StatePanel icon={Building2} title="Organization unavailable" message="The latest organization records could not be loaded." actionLabel="Try again" onAction={()=>{void query.refetch();}}/>;
  const view=query.data;
  return <div className="page-stack management-workspace">
    <header className="page-header"><div><p className="eyebrow">Foundation tools</p><h1>Organization</h1><p className="page-intro">Clear boundaries, reporting lines and effective membership.</p></div><Button variant="secondary" onClick={()=>{void query.refetch();}}><RefreshCw size={16}/> Refresh</Button></header>
    <section className="governance-summary" aria-label="Organization summary"><article className="metric-card"><Building2/><span>Geographic areas</span><strong>{view.geography.length}</strong><small>Headquarters · Country · State · City</small></article><article className="metric-card"><Users/><span>Reporting positions</span><strong>{view.reporting_nodes.length}</strong><small>12 reporting levels</small></article><article className="metric-card"><Users/><span>Active memberships shown</span><strong>{view.members.filter(m=>m.active).length}</strong><small>As of {new Date(view.snapshot_at).toLocaleString()}</small></article></section>
    {view.has_more?<p role="status" className="notice">This overview shows a bounded selection of records. More records exist in this country.</p>:null}
    <p><Link to="/organization/service-areas">Manage verified vendor reach and delivery locations</Link></p>
    <p><Link to="/organization/facilities">Manage warehouses, Micro hubs and physical stock</Link></p>
    <section className="panel"><h2>Geographic structure</h2><p>Country, state and city boundaries provide the geographic authority for service eligibility.</p>{view.geography.length===0?<p className="empty-copy">No approved geographic areas yet.</p>:<div className="table-scroll"><table className="reports-table"><thead><tr><th>Area</th><th>Type</th><th>Parent</th><th>Postal coverage</th></tr></thead><tbody>{view.geography.map(g=><tr key={g.id}><td>{g.name}<br/><small>{g.code}</small></td><td>{g.kind}</td><td>{view.geography.find(p=>p.id===g.parent_id)?.name??"Headquarters"}</td><td>{g.postal_codes.join(", ")||"—"}</td></tr>)}</tbody></table></div>}<GeographyForm key={session.selected_country} session={session} view={view}/></section>
    <section className="panel"><h2>Reporting structure</h2><p>Reporting membership defines operational responsibility. Administrative access is managed separately.</p>{view.reporting_nodes.length===0?<p className="empty-copy">No reporting positions yet. Begin with the National Head.</p>:<div className="table-scroll"><table className="reports-table"><thead><tr><th>Position</th><th>Level</th><th>Reports to</th><th>Geography</th></tr></thead><tbody>{view.reporting_nodes.map(n=><tr key={n.id}><td>{n.name}<br/><small>{n.role_title}</small></td><td>{n.level}</td><td>{view.reporting_nodes.find(p=>p.id===n.parent_id)?.name??"National root"}</td><td>{view.geography.find(g=>g.id===n.geography_id)?.name??n.geography_id}</td></tr>)}</tbody></table></div>}<ReportingForm key={session.selected_country} session={session} view={view}/></section>
    <section className="panel"><h2>Membership</h2><p>Assignments use effective dates and an active participant account. Ending an assignment preserves its history.</p>{view.members.length===0?<p className="empty-copy">No reporting assignments yet.</p>:<div className="table-scroll"><table className="reports-table"><thead><tr><th>Account</th><th>Position</th><th>Assignment</th><th>Effective dates</th></tr></thead><tbody>{view.members.map(m=><tr key={m.id}><td>{m.identity_id}</td><td>{view.reporting_nodes.find(n=>n.id===m.node_id)?.name??m.node_id}</td><td>{m.active?"Active":"Inactive"}{m.is_primary?" · Primary":""}</td><td>{new Date(m.valid_from).toLocaleString()} – {m.valid_until?new Date(m.valid_until).toLocaleString():"Ongoing"}</td></tr>)}</tbody></table></div>}<MembershipForm key={session.selected_country} session={session} view={view}/></section>
  </div>;
}
function GeographyForm({session,view}:{session:AdminSession;view:OrganizationWorkspace}) {
  const [action,setAction]=useState<string>(geographyActions[0][0]),[target,setTarget]=useState(""),[kind,setKind]=useState(session.capabilities.includes("admin.country.global")?"COUNTRY":"STATE");
  const selected=view.geography.find(g=>g.id===target),creating=action==="CREATE_GEOGRAPHY",moving=action==="REPARENT_GEOGRAPHY",level=creating?["HQ","COUNTRY","STATE","CITY"].indexOf(kind)+1:selected?.level??0;
  const parents=view.geography.filter(g=>g.level===level-1&&g.id!==target),global=session.capabilities.includes("admin.country.global");
  return <><h3>Geography change</h3><label>Geography operation<select value={action} onChange={e=>{setAction(e.target.value);setTarget("");}}>{geographyActions.map(([v,l])=><option key={v} value={v}>{l}</option>)}</select></label>
    {!creating?<label>Geography to change<select value={target} onChange={e=>{setTarget(e.target.value);}}><option value="">Choose an area</option>{view.geography.filter(g=>global||g.kind!=="HQ"&&g.kind!=="COUNTRY").map(g=><option key={g.id} value={g.id}>{g.name} · {g.kind}</option>)}</select></label>:<label>Geography type<select value={kind} onChange={e=>{setKind(e.target.value);}}>{(global?["HQ","COUNTRY","STATE","CITY"]:["STATE","CITY"]).map(k=><option key={k}>{k}</option>)}</select></label>}
    <GovernedForm key={`${action}:${target}:${String(selected?.revision??0)}:${kind}`} session={session} label="Request a geography change" section="FOUNDATION_TOOLS" permission={creating?"CREATE":"UPDATE"} build={data=>{
      const id=creating?crypto.randomUUID():target;if(!id)throw new Error("Choose the area to change.");
      const payload:Record<string,unknown>=creating?{id,kind,code:field(data,"code")}:{node_id:id,expected_revision:selected?.revision};
      if(moving)payload.parent_id=field(data,"parent_id");else {
        payload.name=field(data,"name");payload.zone_code=field(data,"zone_code");payload.postal_codes=field(data,"postal_codes").split(",").map(x=>x.trim()).filter(Boolean);payload.radius_meters=integerField(data,"radius_meters");
        const lat=coordinate(data,"latitude",90),lon=coordinate(data,"longitude",180);if((lat===undefined)!==(lon===undefined))throw new Error("Enter both latitude and longitude.");if(lat!==undefined){payload.latitude_microdegrees=lat;payload.longitude_microdegrees=lon;}
        if(creating&&level>1)payload.parent_id=field(data,"parent_id");
      }
      return {domain:"COUNTRY",action,target_id:id,payload};
    }}>
      {(creating&&level>1)||moving?<label>Parent area<select name="parent_id" required defaultValue={selected?.parent_id??""}><option value="">Choose a parent area</option>{parents.map(g=><option key={g.id} value={g.id}>{g.name}</option>)}</select></label>:null}
      {!moving?<><label>Area name<input name="name" required maxLength={160} defaultValue={selected?.name}/></label>{creating?<label>Area code<input name="code" required maxLength={32} defaultValue={kind==="HQ"?"GLOBAL":kind==="COUNTRY"?session.selected_country:""} readOnly={kind==="HQ"||kind==="COUNTRY"}/></label>:null}{level===3?<label>Zone<select name="zone_code" required defaultValue={selected?.zone_code??"NORTH"}>{["NORTH","EAST","WEST","SOUTH"].map(z=><option key={z}>{z}</option>)}</select></label>:null}<label>Postal codes, separated by commas<input name="postal_codes" defaultValue={selected?.postal_codes.join(", ")}/></label><label>Latitude<input name="latitude" inputMode="decimal" defaultValue={selected?.latitude_microdegrees===undefined?"":selected.latitude_microdegrees/1_000_000}/></label><label>Longitude<input name="longitude" inputMode="decimal" defaultValue={selected?.longitude_microdegrees===undefined?"":selected.longitude_microdegrees/1_000_000}/></label><label>Radius in metres<input name="radius_meters" type="number" min="0" max="20000000" step="1" required defaultValue={selected?.radius_meters??0}/></label></>:null}
    </GovernedForm></>;
}
function ReportingForm({session,view}:{session:AdminSession;view:OrganizationWorkspace}) {
  const [action,setAction]=useState<string>(reportingActions[0][0]),[target,setTarget]=useState(""),[level,setLevel]=useState(1);
  const selected=view.reporting_nodes.find(n=>n.id===target),creating=action==="CREATE_REPORTING_NODE",moving=action==="REPARENT_REPORTING_NODE",currentLevel=creating?level:selected?.level??0,definition=view.role_definitions.find(d=>d.level===currentLevel);
  return <><h3>Reporting change</h3><label>Reporting operation<select value={action} onChange={e=>{setAction(e.target.value);setTarget("");}}>{reportingActions.map(([v,l])=><option key={v} value={v}>{l}</option>)}</select></label>{creating?<label>Reporting level<select value={level} onChange={e=>{setLevel(Number(e.target.value));}}>{view.role_definitions.map(d=><option key={d.level} value={d.level}>{d.level} · {d.title}</option>)}</select></label>:<label>Reporting position to change<select value={target} onChange={e=>{setTarget(e.target.value);}}><option value="">Choose a position</option>{view.reporting_nodes.map(n=><option key={n.id} value={n.id}>{n.name} · {n.role_title}</option>)}</select></label>}
    <GovernedForm key={`${action}:${target}:${String(selected?.revision??0)}:${String(level)}`} session={session} label="Request a reporting change" section="FOUNDATION_TOOLS" permission={creating?"CREATE":"UPDATE"} build={data=>{
      const id=creating?crypto.randomUUID():target;if(!id)throw new Error("Choose the reporting position.");
      const payload:Record<string,unknown>=creating?{id,level}:{node_id:id,expected_revision:selected?.revision};
      if(moving)payload.parent_id=field(data,"parent_id");else {payload.name=field(data,"name");payload.geography_id=field(data,"geography_id");if(creating){if(level>1)payload.parent_id=field(data,"parent_id");if(definition?.directions.length)payload.direction=field(data,"direction");if(definition?.division_numbers.length)payload.division_number=integerField(data,"division_number");}}
      return {domain:"COUNTRY",action,target_id:id,payload};
    }}>
      {(creating&&currentLevel>1)||moving?<label>Reports to<select name="parent_id" required defaultValue={selected?.parent_id??""}><option value="">Choose a parent position</option>{view.reporting_nodes.filter(n=>n.level===currentLevel-1).map(n=><option key={n.id} value={n.id}>{n.name}</option>)}</select></label>:null}
      {!moving?<><label>Position name<input name="name" required maxLength={160} defaultValue={selected?.name}/></label><label>Position geography<select name="geography_id" required defaultValue={selected?.geography_id??""}><option value="">Choose an area</option>{view.geography.filter(g=>g.country===session.selected_country&&(currentLevel<=2?g.kind==="COUNTRY":currentLevel===3?g.kind==="STATE":[5,11,12].includes(currentLevel)?g.kind==="CITY":true)).map(g=><option key={g.id} value={g.id}>{g.name} · {g.kind}</option>)}</select></label>{creating&&!!definition?.directions.length?<label>Direction<select name="direction">{definition.directions.map(d=><option key={d}>{d}</option>)}</select></label>:null}{creating&&!!definition?.division_numbers.length?<label>Division<select name="division_number">{definition.division_numbers.map(d=><option key={d}>{d}</option>)}</select></label>:null}</>:null}
    </GovernedForm></>;
}
function MembershipForm({session,view}:{session:AdminSession;view:OrganizationWorkspace}) {
  const [ending,setEnding]=useState(false),[target,setTarget]=useState("");const selected=view.members.find(m=>m.id===target);
  return <><h3>Membership change</h3><label>Membership operation<select value={ending?"END":"ASSIGN"} onChange={e=>{setEnding(e.target.value==="END");setTarget("");}}><option value="ASSIGN">Assign a participant</option><option value="END">End an assignment</option></select></label>
    {ending?<label>Assignment to end<select value={target} onChange={e=>{setTarget(e.target.value);}}><option value="">Choose an assignment</option>{view.members.filter(m=>!m.valid_until).map(m=><option key={m.id} value={m.id}>{m.identity_id} · {view.reporting_nodes.find(n=>n.id===m.node_id)?.name}</option>)}</select></label>:null}
    <GovernedForm key={`${String(ending)}:${target}:${String(selected?.revision??0)}`} session={session} label="Request a membership change" section="FOUNDATION_TOOLS" permission={ending?"UPDATE":"CREATE"} build={data=>{
      const id=ending?target:crypto.randomUUID();if(!id)throw new Error("Choose an assignment.");
      const payload:Record<string,unknown>=ending?{membership_id:id,expected_revision:selected?.revision}:{id,node_id:field(data,"node_id"),identity_id:field(data,"identity_id"),is_primary:data.has("is_primary")};
      for(const date of ending?["valid_until"]:["valid_from","valid_until"]){const value=field(data,date);if(value)payload[date]=new Date(value).toISOString();}
      return {domain:"COUNTRY",action:ending?"END_REPORTING_MEMBER":"ASSIGN_REPORTING_MEMBER",target_id:id,payload};
    }}>
      {!ending?<><label>Participant account reference<input name="identity_id" required maxLength={128}/></label><label>Reporting position<select name="node_id" required><option value="">Choose a position</option>{view.reporting_nodes.map(n=><option key={n.id} value={n.id}>{n.name} · {n.role_title}</option>)}</select></label><label className="checkbox-label"><input name="is_primary" type="checkbox" defaultChecked/>Primary assignment</label><label>Starts at (leave blank for approval time)<input name="valid_from" type="datetime-local"/></label></>:null}
      <label>{ending?"Ends at (leave blank for approval time)":"Ends at (optional)"}<input name="valid_until" type="datetime-local"/></label>
    </GovernedForm></>;
}
