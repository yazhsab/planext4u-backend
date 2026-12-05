import {useEffect, useRef, useState, type ReactNode} from "react";
import {useMutation, useQuery, useQueryClient} from "@tanstack/react-query";
import {Link, useOutletContext} from "react-router";
import {ArrowRight, CalendarDays, CheckCircle2, FilePenLine, LockKeyhole, Plus, RefreshCw, ShieldCheck, Tag} from "lucide-react";
import {APIError, submitOperation, type AdminOperationChange, type AdminOperationInput, type AdminSession} from "../api/client";
import {getPromotion, getPromotions, getVendorPromotionReviews, type PromotionCampaign, type PromotionTerms} from "../api/promotions";
import {Badge} from "../components/badge";
import {Button} from "../components/button";
import {StatePanel} from "../components/state-panel";
import {allows, field} from "../components/governed-form";
import {franchiseMoney, minorToInput, moneyToMinor} from "./franchise-money";
import {VendorBoostRatesPanel} from "./vendor-boost-rates-panel";
import "./promotions-page.css";

const countryCurrency:Record<string,string|undefined> = {IN:"INR", NG:"NGN"};

export function PromotionsPage() {
  const session = useOutletContext<AdminSession>();
  return <CountryPromotions key={`${session.subject_id}:${session.selected_country}`} session={session}/>;
}

function CountryPromotions({session}:{session:AdminSession}) {
  const [cursors, setCursors] = useState([""]);
  const [editing, setEditing] = useState<string|null>(null);
  const [receipt, setReceipt] = useState<AdminOperationChange|null>(null);
  const [showVendorReviews, setShowVendorReviews] = useState(false);
  const editorHeading=useRef<HTMLHeadingElement>(null);
  useEffect(()=>{if(editing!==null){editorHeading.current?.focus();}},[editing]);
  const cursor = cursors.at(-1) ?? "";
  const allowed = session.capabilities.includes("admin.campaign.manage") && allows(session,"COMMUNICATIONS","READ");
  const currency = countryCurrency[session.selected_country];
  const scope = ["admin","promotions",session.subject_id,session.selected_country] as const;
  const query = useQuery({queryKey:[...scope,cursor],queryFn:async({signal})=>{
    const result=await getPromotions(cursor,signal);
    if(result.items.some(item=>item.draft.currency!==currency||item.published&&item.published.terms.currency!==currency))throw new APIError(502,"PROMOTION_SCOPE_INVALID","Campaign currency does not match the selected country.");
    return result;
  },enabled:allowed&&Boolean(currency),retry:false});
  const detail=useQuery({queryKey:[...scope,"campaign",editing],queryFn:async({signal})=>{
    const result=await getPromotion(editing??"",signal);
    if(result.id!==editing||result.draft.currency!==currency||result.published&&result.published.terms.currency!==currency)throw new APIError(502,"PROMOTION_SCOPE_INVALID","Campaign terms do not match this request.");
    return result;
  },enabled:allowed&&Boolean(currency)&&editing!==null&&editing!=="new",retry:false});
  if (!allowed) return <StatePanel icon={LockKeyhole} title="Campaign access restricted" message="Your current role cannot review promotion campaigns."/>;
  if (!currency) return <StatePanel icon={Tag} title="Campaigns unavailable for this country" message="Choose a supported country to review its approved discount terms."/>;
  if (query.isPending) return <StatePanel icon={Tag} title="Loading campaigns" message="Checking draft revisions and independently approved offers."/>;
  const legacy = query.error instanceof APIError && query.error.status === 404;
  if (query.isError && !legacy) return <StatePanel icon={Tag} title="Campaigns unavailable" message="The current promotion terms could not be verified." actionLabel="Try again" onAction={()=>{void query.refetch();}}/>;
  const view = query.data;
  const selected = detail.isError?undefined:detail.data;
  const enabled = !legacy && Boolean(view?.enabled);
  const refresh = () => {void query.refetch();};
  return <div className="page-stack promotion-workspace">
    <header className="page-header"><div><p className="eyebrow">Campaigns · {session.selected_country}</p><h1>Offers with clear terms.</h1><p className="page-intro">Prepare a discount, review its exact terms and obtain independent approval before customers use it.</p></div><Button variant="secondary" onClick={refresh}><RefreshCw size={16} aria-hidden="true"/>Refresh campaigns</Button></header>
    {receipt?<div className="promotion-receipt" role="status"><CheckCircle2 size={20} aria-hidden="true"/><div><strong>{receipt.status==="EXECUTED"?"Campaign draft saved":"Approval requested"}</strong><p>{receipt.status==="EXECUTED"?"Review the saved draft, then request publication when its terms are ready.":"A different authorized administrator must approve this exact change."} <Link to="/operations">View privileged operations</Link></p></div></div>:null}
    {!enabled?<section className="promotion-notice" aria-label="Campaign publication status"><LockKeyhole size={21} aria-hidden="true"/><div><h2>Campaign publication is off</h2><p>Governed discount publishing is unavailable in this country. Existing administrative campaign operations remain available in the operations workspace.</p><Link to="/operations">Open privileged operations <ArrowRight size={14} aria-hidden="true"/></Link></div></section>:null}
    <section className="panel promotion-library" aria-labelledby="vendor-review-title">
      <div className="section-heading">
        <div>
          <h2 id="vendor-review-title">Vendor proposals</h2>
          <p>Review the proposed terms for planning. Placement and spending are handled separately.</p>
        </div>
        <Button variant="secondary" aria-expanded={showVendorReviews} onClick={() => {setShowVendorReviews(open => !open);}}>
          {showVendorReviews ? "Hide vendor proposals" : "Review vendor proposals"}
        </Button>
      </div>
      {showVendorReviews && <VendorPromotionReviews session={session} />}
    </section>
    <VendorBoostRatesPanel session={session}/>
    <div className="promotion-layout">
      <section className="panel promotion-library" aria-labelledby="promotion-library-title">
        <div className="section-heading"><div><p className="eyebrow">01 · Campaign library</p><h2 id="promotion-library-title">Drafts & approved offers</h2><p>Each published offer retains the terms and revision approved for checkout.</p></div><Button disabled={!enabled} onClick={()=>{setEditing("new");setReceipt(null);}}><Plus size={16} aria-hidden="true"/>New campaign</Button></div>
        {!view?.items.length?<div className="promotion-empty"><Tag size={30} aria-hidden="true"/><h3>No campaign records on this page</h3><p>{enabled?"Create a draft with an explicit discount, purchase minimum and availability period.":"Published campaign records will appear here when governed promotions are configured."}</p></div>:<div className="promotion-cards">{view.items.map(item=><CampaignCard key={item.id} campaign={item} enabled={enabled} selected={editing===item.id} select={()=>{setEditing(item.id);setReceipt(null);}}/>)}</div>}
        <div className="pagination"><Button variant="secondary" disabled={cursors.length===1} onClick={()=>{setCursors(old=>old.slice(0,-1));setEditing(null);}}>Previous campaigns</Button><Button variant="secondary" disabled={!view?.next_cursor} onClick={()=>{if(view?.next_cursor){setCursors(old=>[...old,view.next_cursor??""]);setEditing(null);}}}>Next campaigns</Button></div>
      </section>
      <aside className="panel promotion-workflow"><ShieldCheck size={24} aria-hidden="true"/><p className="eyebrow">A controlled launch</p><h2>Three steps to a live offer</h2><ol><li><strong>Prepare the draft</strong><span>Set the code, discount, purchase minimum, amount cap and dates.</span></li><li><strong>Review the saved revision</strong><span>The exact draft fingerprint travels with the publication request.</span></li><li><strong>Obtain independent approval</strong><span>A different authorized administrator with fresh MFA approves publication or pause.</span></li></ol><Link to="/operations">Review pending approvals <ArrowRight size={15} aria-hidden="true"/></Link></aside>
    </div>
    {enabled&&editing!==null?<section className="panel promotion-editor"><div className="section-heading"><div><p className="eyebrow">02 · Define the offer</p><h2 tabIndex={-1} ref={editorHeading}>{editing==="new"?"New campaign draft":"Review & edit campaign"}</h2><p>Amounts are in {currency}. Dates use your device time zone and are stored as exact UTC instants.</p></div><Button variant="quiet" onClick={()=>{setEditing(null);}}>Close editor</Button></div>
      {editing!=="new"&&detail.isPending?<p role="status">Loading the exact saved campaign revision…</p>:editing!=="new"&&detail.isError?<StatePanel icon={Tag} title="Saved campaign unavailable" message="The saved terms could not be verified. Refresh this campaign before requesting a change." actionLabel="Retry campaign" onAction={()=>{void detail.refetch();}}/>:<CampaignEditor key={`${editing}:${String(selected?.revision??0)}`} session={session} currency={currency} campaign={editing==="new"?undefined:selected} scope={scope} onSaved={change=>{setReceipt(change);setEditing(change.command.target_id);}}/>}
    </section>:null}
  </div>;
}

function VendorPromotionReviews({session}: {session: AdminSession}) {
  const [cursors, setCursors] = useState([""]);
  const [selectedID, setSelectedID] = useState<string>();
  const [receipt, setReceipt] = useState<AdminOperationChange>();
  const scope = ["admin", "vendor-promotion-reviews", session.subject_id, session.selected_country] as const;
  const queue = useQuery({
    queryKey: [...scope, cursors.at(-1)],
    queryFn: ({signal}) => getVendorPromotionReviews(cursors.at(-1) ?? "", signal),
    retry: false,
  });
  if (queue.isPending) return <p role="status">Loading vendor proposals…</p>;
  if (queue.isError) {
    return <StatePanel icon={Tag} title="Vendor proposals unavailable" message="The review queue could not be verified." actionLabel="Try again" onAction={() => {void queue.refetch();}} />;
  }
  const selected = queue.data.items.find(item => item.id === selectedID);
  const next = queue.data.next_cursor;
  const choosePage = (change: (pages: string[]) => string[]) => {
    setCursors(change);
    setSelectedID(undefined);
  };
  return <>
    {receipt && <p role="status">Decision requested for {receipt.command.target_id}. <Link to="/operations">Open independent approvals</Link></p>}
    {queue.data.items.length === 0 && <p>No vendor proposals are pending on this page.</p>}
    <div className="promotion-cards">
      {queue.data.items.map(item => <article className="promotion-card" key={item.id}>
        <header><div><p className="promotion-code">{item.kind}</p><h3>{item.title}</h3></div><Badge tone="neutral">Pending review</Badge></header>
        <dl className="promotion-terms">
          <div><dt>Proposed budget</dt><dd>{Number.isSafeInteger(item.budget.amount_minor) ? franchiseMoney(item.budget.amount_minor, item.budget.currency) : "Outside display range"}</dd></div>
          <div><dt>Vendor</dt><dd>{item.vendor_id}</dd></div>
          <div className="promotion-period"><dt>Proposed availability</dt><dd>{timestamp(item.starts_at)} — {timestamp(item.ends_at)}</dd></div>
        </dl>
        <footer><span>Revision {item.revision} · <code>{item.id}</code></span><Button variant="secondary" onClick={() => {setSelectedID(item.id);}} aria-label={`Review vendor proposal ${item.title}`}>Review proposal</Button></footer>
      </article>)}
    </div>
    <div className="pagination">
      <Button variant="secondary" disabled={cursors.length === 1} onClick={() => {choosePage(old => old.slice(0, -1));}}>Previous proposals</Button>
      <Button variant="secondary" disabled={!next} onClick={() => {if (next) choosePage(old => [...old, next]);}}>Next proposals</Button>
      <Button variant="quiet" onClick={() => {void queue.refetch();}}>Refresh proposals</Button>
    </div>
    {selected && <PromotionAction key={`${selected.id}:${String(selected.revision)}`} session={session} scope={scope}
      label={`Request decision for ${selected.title}`} permissions={["PUBLISH"]} submitLabel="Request review decision" onSaved={setReceipt}
      build={data => {
        const decision = field(data, "decision");
        if (decision === "approve" && Number.isSafeInteger(selected.budget.amount_minor)) {
          return {domain: "CAMPAIGN", action: "APPROVE_VENDOR_PROMOTION_REVIEW", target_id: selected.id, payload: {expected_revision: selected.revision}};
        }
        if (["NEEDS_CHANGES", "POLICY_CONCERN", "INELIGIBLE_TERMS"].includes(decision)) {
          return {domain: "CAMPAIGN", action: "REJECT_VENDOR_PROMOTION_REVIEW", target_id: selected.id, payload: {expected_revision: selected.revision, reason_code: decision}};
        }
        throw new Error("Choose a decision for this saved proposal.");
      }}>
      <h3>{selected.title}</h3>
      <p>A second administrator with fresh MFA must approve this decision.</p>
      <label>Review decision<select name="decision" required defaultValue="">
        <option value="">Choose a decision</option>
        <option value="approve" disabled={!Number.isSafeInteger(selected.budget.amount_minor)}>Approve for planning</option>
        <option value="NEEDS_CHANGES">Reject with changes needed</option>
        <option value="POLICY_CONCERN">Reject for a policy concern</option>
        <option value="INELIGIBLE_TERMS">Reject ineligible terms</option>
      </select></label>
    </PromotionAction>}
  </>;
}

function CampaignCard({campaign,enabled,selected,select}:{campaign:PromotionCampaign;enabled:boolean;selected:boolean;select:()=>void}) {
  const published = campaign.published;
  return <article className={`promotion-card${selected?" promotion-card-selected":""}`}>
    <header><div><p className="promotion-code">{campaign.draft.code}</p><h3>{campaign.draft.title}</h3></div><Badge tone={published?"success":"neutral"}>{published?"Published revision":"Draft only"}</Badge></header>
    {published?<div className="promotion-approved"><span><ShieldCheck size={15} aria-hidden="true"/>Approved checkout terms · revision {published.revision}</span><strong>{minorToInput(published.terms.discount_basis_points)}% off <code>{published.terms.code}</code></strong><OfferTerms terms={published.terms}/></div>:<p className="promotion-draft-copy">Save the draft and request independent approval to publish.</p>}
    {published&&published.draft_revision!==campaign.draft_revision?<p className="promotion-draft-copy"><FilePenLine size={15} aria-hidden="true"/>The working draft has changes awaiting publication.</p>:null}
    <footer><span>Draft revision {campaign.draft_revision}</span><Button variant="secondary" disabled={!enabled} onClick={select} aria-label={`Review campaign ${campaign.draft.code}`}>Review campaign</Button></footer>
  </article>;
}

function OfferTerms({terms}:{terms:PromotionTerms}) {
  return <dl className="promotion-terms"><div><dt>Purchase minimum</dt><dd>{franchiseMoney(terms.minimum_subtotal_minor,terms.currency)}</dd></div><div><dt>Maximum discount</dt><dd>{terms.maximum_discount_minor===0?"No additional amount cap":franchiseMoney(terms.maximum_discount_minor,terms.currency)}</dd></div><div className="promotion-period"><dt><CalendarDays size={13} aria-hidden="true"/>Availability</dt><dd>{timestamp(terms.starts_at)} — {timestamp(terms.ends_at)}</dd></div></dl>;
}

function CampaignEditor({session,currency,campaign,scope,onSaved}:{session:AdminSession;currency:string;campaign?:PromotionCampaign;scope:readonly string[];onSaved:(change:AdminOperationChange)=>void}) {
  const [target] = useState(()=>campaign?.id??crypto.randomUUID());
  return <div className="promotion-editor-grid">
    <PromotionAction session={session} scope={scope} label="Save campaign draft" permissions={["CREATE","UPDATE"]} submitLabel="Save draft" onSaved={onSaved} build={data=>{
      const code=field(data,"code").toUpperCase(),title=field(data,"title");
      if(!/^[A-Z0-9][A-Z0-9_-]{2,31}$/.test(code))throw new Error("Use a code of 3–32 letters, numbers, underscores or hyphens.");
      if(campaign&&code!==campaign.draft.code)throw new Error("Create a new campaign to use a different promotion code.");
      if(title.length<2||title.length>160||/[\r\n\0]/.test(title))throw new Error("Enter a campaign title of 2–160 characters on one line.");
      const minimum=moneyToMinor(field(data,"minimum")), maximum=moneyToMinor(field(data,"maximum")), basis=moneyToMinor(field(data,"percent"));
      if(basis>10_000)throw new Error("Discount percentage must be between 0 and 100.");
      const starts=instant(field(data,"starts"),campaign?.draft.starts_at),ends=instant(field(data,"ends"),campaign?.draft.ends_at);
      if(Date.parse(ends)<=Date.parse(starts))throw new Error("The end must be after the start.");
      return {domain:"CAMPAIGN",action:"UPSERT",target_id:target,payload:{expected_revision:campaign?.revision??0,terms:{code,title,currency,minimum_subtotal_minor:minimum,maximum_discount_minor:maximum,discount_basis_points:basis,starts_at:starts,ends_at:ends}}};
    }}>
      <label>Campaign title<input name="title" required minLength={2} maxLength={160} defaultValue={campaign?.draft.title}/></label>
      <label>Promotion code<input name="code" required minLength={3} maxLength={32} autoComplete="off" autoCapitalize="characters" readOnly={Boolean(campaign)} aria-describedby={campaign?"promotion-code-help":undefined} defaultValue={campaign?.draft.code}/></label>
      {campaign?<p className="promotion-help" id="promotion-code-help">Create a new campaign to use a different promotion code.</p>:null}
      <div className="promotion-field-pair"><label>Discount percentage<input name="percent" required inputMode="decimal" placeholder="Enter percentage" defaultValue={campaign?minorToInput(campaign.draft.discount_basis_points):undefined}/></label><label>Purchase minimum ({currency})<input name="minimum" required inputMode="decimal" placeholder="Enter amount" defaultValue={campaign?minorToInput(campaign.draft.minimum_subtotal_minor):undefined}/></label></div>
      <label>Maximum discount ({currency})<input name="maximum" required inputMode="decimal" aria-describedby="promotion-cap-help" placeholder="Enter amount" defaultValue={campaign?minorToInput(campaign.draft.maximum_discount_minor):undefined}/></label><p className="promotion-help" id="promotion-cap-help">Enter 0 explicitly for no additional per-order amount cap.</p>
      <div className="promotion-field-pair"><label>Starts at<input name="starts" type="datetime-local" step="0.001" required defaultValue={campaign?localInput(campaign.draft.starts_at):undefined}/></label><label>Ends at<input name="ends" type="datetime-local" step="0.001" required defaultValue={campaign?localInput(campaign.draft.ends_at):undefined}/></label></div>
    </PromotionAction>
    <div className="promotion-publish"><p className="eyebrow">03 · Independent approval</p><h3>Publish the saved terms</h3>{campaign?<><OfferTerms terms={campaign.draft}/><p>Draft <strong>{campaign.draft.code}</strong> · {minorToInput(campaign.draft.discount_basis_points)}% off · revision {campaign.draft_revision}</p><PromotionAction session={session} scope={scope} label="Request campaign publication" permissions={["PUBLISH"]} submitLabel="Request publication" onSaved={onSaved} build={()=>({domain:"CAMPAIGN",action:"ACTIVATE",target_id:campaign.id,payload:{expected_revision:campaign.revision,expected_draft_revision:campaign.draft_revision,draft_fingerprint:campaign.draft_fingerprint}})}><p>Publication applies the saved revision shown here. Save any form edits before requesting publication.</p></PromotionAction>
      {campaign.published?<div className="promotion-pause"><h3>Pause future use</h3><PromotionAction session={session} scope={scope} label="Request campaign pause" permissions={["PUBLISH"]} submitLabel="Request pause" onSaved={onSaved} build={()=>({domain:"CAMPAIGN",action:"PAUSE",target_id:campaign.id,payload:{expected_revision:campaign.revision}})}><p>Request independent approval to stop new purchases using this published offer. Purchased order terms remain available for recovery.</p></PromotionAction></div>:null}</>:<p>Save a draft first. Its verified revision and exact terms will appear here for publication review.</p>}</div>
  </div>;
}

function PromotionAction({session,scope,label,permissions,submitLabel,build,onSaved,children}:{session:AdminSession;scope:readonly string[];label:string;permissions:string[];submitLabel:string;build:(data:FormData)=>Omit<AdminOperationInput,"reason">;onSaved:(change:AdminOperationChange)=>void;children:ReactNode}) {
  const client=useQueryClient(),[error,setError]=useState("");
  const permitted=permissions.every(permission=>allows(session,"COMMUNICATIONS",permission));
  const fresh=session.assurance.fresh_auth&&session.assurance.mfa_satisfied;
  const mutation=useMutation({mutationFn:async(input:AdminOperationInput)=>{
    const change=await submitOperation(input,session.csrf_token);
    if(change.country!==session.selected_country||change.requested_by!==session.subject_id||change.command.domain!==input.domain||change.command.action!==input.action||change.command.target_id!==input.target_id)throw new Error("The response could not be matched to this campaign request. Review privileged operations before trying again.");
    return change;
  },onSuccess:change=>{onSaved(change);void client.invalidateQueries({queryKey:scope});void client.invalidateQueries({queryKey:["admin","operations"]});}});
  return <form aria-label={label} className="promotion-form" onSubmit={event=>{
    event.preventDefault();setError("");if(!permitted||!fresh||mutation.isPending||mutation.isSuccess)return;
    const data=new FormData(event.currentTarget);
    try {const reason=field(data,"reason");if(reason.length<8||reason.length>500)throw new Error("Explain the verified reason in 8–500 characters.");mutation.mutate({...build(data),reason});}catch(caught){setError(caught instanceof Error?caught.message:"Check the campaign terms.");}
  }}><fieldset disabled={!permitted||!fresh||mutation.isPending||mutation.isSuccess}>{children}<label>Change reason<textarea name="reason" required minLength={8} maxLength={500}/></label><Button type="submit">{mutation.isPending?"Submitting…":submitLabel}</Button></fieldset>
    {!permitted?<p className="promotion-help">Your permissions allow viewing this campaign.</p>:!fresh?<a href="/login?reauth=mfa">Refresh MFA to request this change</a>:null}
    {error||mutation.error?<p role="alert">{error||(mutation.error instanceof Error?mutation.error.message:"The campaign request could not be confirmed. Review privileged operations before trying again.")}</p>:null}
  </form>;
}

function timestamp(value:string):string {return new Intl.DateTimeFormat(undefined,{dateStyle:"medium",timeStyle:"short"}).format(new Date(value));}
function localInput(value:string):string {
  const date=new Date(value),pad=(part:number,size=2)=>String(part).padStart(size,"0");
  return `${String(date.getFullYear())}-${pad(date.getMonth()+1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}.${pad(date.getMilliseconds(),3)}`;
}
function instant(value:string,original?:string):string {
  const parts=/^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2})(?::(\d{2})(?:\.(\d{1,3}))?)?$/.exec(value);
  if(original&&parts&&`${parts[1]??""}:${parts[2]??"00"}.${(parts[3]??"").padEnd(3,"0")}`===localInput(original))return original;
  const date=new Date(value);if(!value||!Number.isFinite(date.valueOf())||date.getFullYear()<1970||date.getFullYear()>9999)throw new Error("Enter a valid start and end time.");
  return date.toISOString();
}
