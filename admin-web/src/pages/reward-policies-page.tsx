import {useState} from "react";
import {useQuery} from "@tanstack/react-query";
import {useOutletContext} from "react-router";
import {Gift,LockKeyhole,RefreshCw} from "lucide-react";
import {type AdminSession} from "../api/client";
import {getCreatorRewardPolicies,getRegistrationRewardPolicies,type CreatorRewardPolicy,type CreatorRule,type RegistrationRewardPolicy} from "../api/reward-policies";
import {Button} from "../components/button";
import {StatePanel} from "../components/state-panel";
import {field,GovernedForm,integerField} from "../components/governed-form";

export function RewardPoliciesPage() {
  const session=useOutletContext<AdminSession>();
  return <CountryRewards key={session.selected_country} session={session}/>;
}
function CountryRewards({session}:{session:AdminSession}) {
  const allowed=session.capabilities.includes("admin.policy.manage");
  const registration=useQuery({queryKey:["reward-policies","registration",session.selected_country],queryFn:({signal})=>getRegistrationRewardPolicies(signal),enabled:allowed});
  const creator=useQuery({queryKey:["reward-policies","creator",session.selected_country],queryFn:({signal})=>getCreatorRewardPolicies(signal),enabled:allowed});
  if(!allowed)return <StatePanel icon={LockKeyhole} title="Access restricted" message="Reward policies are not available for your role."/>;
  if(registration.isPending||creator.isPending)return <StatePanel icon={Gift} title="Loading reward programs" message="Checking the currently approved country policies."/>;
  if(registration.isError||creator.isError)return <StatePanel icon={Gift} title="Reward policies unavailable" message="Current reward authority could not be verified." actionLabel="Try again" onAction={()=>{void registration.refetch();void creator.refetch();}}/>;
  const current=registration.data.policy??undefined, social=creator.data.policies[0];
  return <div className="page-stack management-workspace">
    <header className="page-header"><div><p className="eyebrow">Program setup</p><h1>Reward programs</h1><p className="page-intro">Approve explicit point amounts, expiry and eligibility before future rewards can be earned.</p></div><Button variant="secondary" onClick={()=>{void registration.refetch();void creator.refetch();}}><RefreshCw size={16}/>Refresh</Button></header>
    <section className="panel"><h2>Registration and onboarding</h2><p>{current?`Revision ${String(current.revision)} · ${current.active?"Enabled":"Paused"}`:"No registration reward policy has been approved."}</p><p>Welcome points require an eligible verified registration and current mandatory terms. Referral points additionally require completed onboarding. Optional tracking and location consent never condition these rewards.</p>{current?<p>New eligible accounts begin at {new Date(current.eligible_created_from).toLocaleString()}. This enrollment boundary remains fixed across revisions.</p>:null}<RegistrationForm key={String(current?.revision??0)} session={session} current={current}/></section>
    <section className="panel"><h2>Creator rewards</h2><p>{social?`Revision ${String(social.revision)} · ${social.enabled?"Enabled":"Paused"}`:"No creator reward policy has been approved."}</p><p>Creators explicitly enroll. Only current eligible interactions contribute to thresholds; qualified views use foreground/playback evidence. Subscriber conversion means an explicitly approved accepted follow.</p><dl className="reward-statistics"><div><dt>Wallet credited</dt><dd>{creator.data.applied_claims}</dd></div><div><dt>Pending</dt><dd>{creator.data.pending_claims}</dd></div><div><dt>Waiting for budget</dt><dd>{creator.data.waiting_budget_claims}</dd></div><div><dt>Closed or rejected</dt><dd>{creator.data.rejected_claims}</dd></div></dl><CreatorForm key={String(social?.revision??0)} session={session} current={social}/></section>
  </div>;
}
function RegistrationForm({session,current}:{session:AdminSession;current?:RegistrationRewardPolicy}) {
  return <GovernedForm session={session} label="Publish registration reward policy" section="PROGRAM_SETUP" permission="PUBLISH" build={data=>{
    const welcome=integerField(data,"welcome"),sender=integerField(data,"sender"),recipient=integerField(data,"recipient"),welcomeExpiry=integerField(data,"welcome-expiry"),referralExpiry=integerField(data,"referral-expiry"),devices=integerField(data,"devices");
    if([welcome,sender,recipient,welcomeExpiry,referralExpiry,devices].some(v=>v<0))throw new Error("Reward amounts, expiry and limits must be nonnegative whole numbers.");
    if((sender===0)!==(recipient===0))throw new Error("Configure both referral amounts together, or set both to zero.");
    if((welcome===0)!==(welcomeExpiry===0)||(recipient===0)!==(referralExpiry===0))throw new Error("Enabled rewards require an expiry; disabled rewards use zero expiry.");
    if((welcome===0&&devices!==0)||(welcome>0&&(devices<1||devices>100)))throw new Error("Welcome rewards require an explicit device account limit from 1 to 100; otherwise use zero.");
    if(data.has("active")&&welcome===0&&sender===0)throw new Error("Enter at least one reward before enabling the program.");
    const version=field(data,"version");if(version===current?.version)throw new Error("Use a new immutable policy version.");
    return {domain:"POLICY",action:"PUBLISH_REGISTRATION_REWARD_POLICY",target_id:crypto.randomUUID(),payload:{expected_revision:current?.revision??0,version,active:data.has("active"),...(current?{eligible_created_from:current.eligible_created_from}:{}),welcome_points:welcome,referral_sender_points:sender,referral_recipient_points:recipient,welcome_expiry_seconds:welcomeExpiry,referral_expiry_seconds:referralExpiry,welcome_device_account_limit:devices,require_distinct_referral_device:data.has("distinct")}};
  }}>
    <label>New registration policy version<input name="version" required maxLength={128} pattern="[A-Za-z0-9._:-]+"/></label>
    <p>Enter approved amounts only. Enter zero for each disabled reward and its expiry.</p>
    <Whole name="welcome" label="Welcome points" value={current?.welcome_points}/><Whole name="welcome-expiry" label="Welcome expiry (seconds)" value={current?.welcome_expiry_seconds}/><Whole name="devices" label="Welcome accounts per device" value={current?.welcome_device_account_limit}/>
    <Whole name="sender" label="Referrer points" value={current?.referral_sender_points}/><Whole name="recipient" label="Referred customer points" value={current?.referral_recipient_points}/><Whole name="referral-expiry" label="Referral expiry (seconds)" value={current?.referral_expiry_seconds}/>
    <label className="checkbox-label"><input name="distinct" type="checkbox" defaultChecked={current?.require_distinct_referral_device??false}/>Require distinct registration devices for referrals</label>
    <label className="checkbox-label"><input name="active" type="checkbox" defaultChecked={current?.active??false}/>Enable registration and onboarding rewards</label>
  </GovernedForm>;
}
function Whole({name,label,value,min=0}:{name:string;label:string;value?:number;min?:number}) {return <label>{label}<input name={name} type="number" inputMode="numeric" required min={min} step="1" max={Number.MAX_SAFE_INTEGER} defaultValue={value??""}/></label>;}
function CreatorForm({session,current}:{session:AdminSession;current?:CreatorRewardPolicy}) {
  const [rules,setRules]=useState<{id:string;original?:CreatorRule}[]>(current?.rules.map(original=>({id:original.id,original}))??[]);
  return <GovernedForm session={session} label="Publish creator reward policy" section="PROGRAM_SETUP" permission="PUBLISH" build={data=>{
    const cap=integerField(data,"cap"),minimum=integerField(data,"minimum"),ttl=integerField(data,"ttl"),expiry=integerField(data,"expiry"),retention=integerField(data,"retention"),conversion=field(data,"conversion");
    if(cap<1||cap>1e9||minimum<1||minimum>300||ttl<=minimum||ttl>3600||expiry<86400||expiry>94608000||retention<1||retention>90)throw new Error("Check the displayed program limits and expiry ranges.");
    const accepted=rules.map(({id,original})=>{
      if(original)return original;
      const source=field(data,`${id}-source`),metric=field(data,`${id}-metric`),threshold=integerField(data,`${id}-threshold`),points=integerField(data,`${id}-points`);
      if(threshold<1||threshold>10000||points<1||points>cap||(source==="CREATOR")!==(metric==="SUBSCRIBER_CONVERSION"))throw new Error("Each rule needs a matching source/metric, a threshold from 1 to 10,000 and points within the daily cap.");
      return {id,source_kind:source,metric,unique_actor_threshold:threshold,points};
    });
    if(accepted.some(r=>r.metric==="SUBSCRIBER_CONVERSION")&&conversion!=="ACCEPTED_FOLLOW")throw new Error("Explicitly approve accepted-follow subscriber conversion before adding a subscriber rule.");
    if(data.has("enabled")&&!accepted.length)throw new Error("Add an approved rule before enabling creator rewards.");
    return {domain:"POLICY",action:"SET_SOCIAL_REWARD_POLICY",target_id:crypto.randomUUID(),payload:{expected_revision:current?.revision??0,enabled:data.has("enabled"),...(conversion?{subscriber_conversion:conversion}:{}),minimum_view_seconds:minimum,view_session_ttl_seconds:ttl,reward_expiry_seconds:expiry,creator_daily_points_cap:cap,telemetry_retention_days:retention,rules:accepted}};
  }}>
    <Whole name="minimum" label="Minimum qualified view (1–300 seconds)" value={current?.minimum_view_seconds} min={1}/><Whole name="ttl" label="View session lifetime (up to 3,600 seconds)" value={current?.view_session_ttl_seconds} min={2}/><Whole name="expiry" label="Reward expiry (86,400–94,608,000 seconds)" value={current?.reward_expiry_seconds} min={86400}/><Whole name="cap" label="Creator daily point cap" value={current?.creator_daily_points_cap} min={1}/><Whole name="retention" label="Interaction retention (1–90 days)" value={current?.telemetry_retention_days} min={1}/>
    <label>Subscriber conversion<select name="conversion" defaultValue={current?.subscriber_conversion??""}><option value="">Subscriber rewards unavailable</option><option value="ACCEPTED_FOLLOW">Accepted follow</option></select></label>
    <fieldset className="attribute-editor"><legend>Approved threshold rules</legend><p>Published rule terms are immutable. Remove a rule to stop its future use; add a new rule when terms change.</p>{rules.map(({id,original},index)=><fieldset key={id}><legend>Rule {index+1}</legend>{original?<p>{original.source_kind} · {original.metric} · {original.unique_actor_threshold} distinct eligible actors · {original.points} points</p>:<><label>Rule {index+1} source<select name={`${id}-source`}><option value="POST">Post</option><option value="REEL">Reel</option><option value="CREATOR">Creator subscriptions</option></select></label><label>Rule {index+1} metric<select name={`${id}-metric`}><option value="QUALIFIED_VIEW">Qualified view</option><option value="LIKE">Like</option><option value="COMMENT">Comment</option><option value="SHARE">Share</option><option value="SUBSCRIBER_CONVERSION">Subscriber conversion</option></select></label><Whole name={`${id}-threshold`} label={`Rule ${String(index+1)} distinct actor threshold`} min={1}/><Whole name={`${id}-points`} label={`Rule ${String(index+1)} points`} min={1}/></>}<Button type="button" variant="quiet" onClick={()=>{setRules(old=>old.filter(r=>r.id!==id));}}>Remove rule {index+1}</Button></fieldset>)}<Button type="button" variant="secondary" disabled={rules.length>=16} onClick={()=>{setRules(old=>[...old,{id:crypto.randomUUID()}]);}}>Add threshold rule</Button></fieldset>
    <label className="checkbox-label"><input name="enabled" type="checkbox" defaultChecked={current?.enabled??false}/>Enable creator rewards</label>
  </GovernedForm>;
}
