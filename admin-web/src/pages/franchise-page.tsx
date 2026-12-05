import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useOutletContext } from "react-router";
import { Building2, CircleDollarSign, LockKeyhole, RefreshCw } from "lucide-react";
import { getFranchise, submitOperation, type AdminSession, type AdminOperationInput, type FranchiseWorkspace } from "../api/client";
import { Button } from "../components/button";
import { StatePanel } from "../components/state-panel";
import { FranchiseInputs } from "./franchise-inputs";
export {moneyToMinor} from "./franchise-money";
import {moneyToMinor, franchiseMoney as money, minorToInput as costInput} from "./franchise-money";
import {FranchisePayouts} from "./franchise-payouts";
const actions = [['PUBLISH_FINANCIAL_RULES', 'Publish financial rules'], ['CREATE_CENTER', 'Add franchise centre'], ['UPDATE_CENTER_RADIUS', 'Change centre radius'], ['GRANT_LICENSE', 'Verify and grant a licence'], ['REVOKE_LICENSE', 'Revoke a licence'], ['RECORD_PROFIT', 'Record verified source costs'], ['AMEND_PROFIT', 'Correct an approved cost record'], ['POST_DISTRIBUTION', 'Close a profit period'], ['REVERSE_DISTRIBUTION', 'Reverse a distribution']] as const;
const costFields = [["cogs_minor", "Cost of goods sold"], ["supplier_payables_minor", "Additional supplier payables"], ["operating_expenses_minor", "Operating expenses"], ["delivery_subsidies_minor", "Delivery subsidies"], ["taxes_minor", "Applicable taxes"]] as const;
export function FranchisePage() {
    const session = useOutletContext<AdminSession>();
    const query = useQuery({ queryKey: ["franchise", session.selected_country], queryFn: ({ signal }) => getFranchise(signal), enabled: session.capabilities.includes("admin.franchise.manage") });
    if (!session.capabilities.includes("admin.franchise.manage"))
        return <StatePanel icon={LockKeyhole} title="Access restricted" message="Your role does not include franchise finance."/>;
    if (query.isPending)
        return <StatePanel icon={Building2} title="Loading franchise finance" message="Restoring the latest approved statements."/>;
    if (query.isError)
        return <StatePanel icon={Building2} title="Franchise finance unavailable" message="The workspace could not be loaded. Try again." actionLabel="Try again" onAction={() => { void query.refetch(); }}/>;
    const view = query.data, posted = view.statements.filter(s => s.state === "POSTED" && !s.requires_reconciliation), currency = session.selected_country === "NG" ? "NGN" : "INR";
    const profit = posted.reduce((s, v) => s + BigInt(v.net_profit_minor), 0n), unallocated = posted.reduce((s, v) => s + v.pools.reduce((n, p) => n + BigInt(p.pool.unallocated_minor), 0n), 0n);
    return <div className="page-stack franchise-workspace">
  <header className="page-header"><div><p className="eyebrow">Financial operations</p><h1>Franchise finance</h1><p className="page-intro">Verified profit. Clear ownership. Every allocation accounted for.</p></div><Button variant="secondary" onClick={() => { void query.refetch(); }}><RefreshCw size={16}/> Refresh</Button></header>
  <section className="governance-summary" aria-label="Franchise summary">
   <article className="metric-card"><Building2 /><span>Franchise centres</span><strong>{view.centers.length}</strong><small>Micro · Mini · Master</small></article>
   <article className="metric-card"><CircleDollarSign /><span>Recognized net profit</span><strong>{money(profit, currency)}</strong><small>Posted periods shown below</small></article>
   <article className="metric-card"><LockKeyhole /><span>Unallocated pools</span><strong>{money(unallocated, currency)}</strong><small>Held when a tier has no eligible holders</small></article>
  </section>
  <section className="panel"><div className="section-heading"><div><h2>Franchise network</h2><p>Default radii: Micro 5 km, Mini 20 km and Master 200 km. Period close requires 4 Micro centres per Mini and 10 Mini centres per Master, with complete postal coverage.</p></div></div>
   {view.centers.length === 0 ? <p className="empty-copy">No centres have been approved. Add the Master centre, its Mini centres, and their Micro centres to establish the network.</p> : <div className="table-scroll"><table className="reports-table"><thead><tr><th>Name</th><th>Tier</th><th>Radius</th><th>Postal codes</th></tr></thead><tbody>{view.centers.map(c => <tr key={c.id}><td>{c.name}</td><td>{c.tier}</td><td>{c.radius_meters / 1000} km</td><td>{c.postal_codes.join(", ")}</td></tr>)}</tbody></table></div>}
  </section>
  <section className="panel"><h2>New financial operation</h2><p>Every change requires a reason, fresh MFA, and approval by a different authorized administrator. An accrued share is not a bank payment.</p><FranchiseForm session={session} view={view}/></section>
  <section className="panel"><div className="section-heading"><div><h2>Profit statements</h2><p>Latest 100 periods. Tier pools use 8% Micro, 9% Mini and 7% Master. Losses are preserved and do not generate payouts.</p></div></div>
   {view.statements.length === 0 ? <p className="empty-copy">No closed periods yet. Verified costs and settled revenue are required before a period can close.</p> : view.statements.map(s => <details key={s.id} className="franchise-statement"><summary><span>{new Date(s.period.starts_at).toLocaleDateString()} – {new Date(s.period.ends_at).toLocaleDateString()}</span><strong>{money(s.net_profit_minor, s.currency)}</strong><span>{s.requires_reconciliation ? "Review required" : s.state}</span></summary>{s.requires_reconciliation ? <p role="alert">Source revenue or completion records changed after this close. Review and reverse this statement before allocating funds.</p> : null}<p>{s.source_count} source records · Retained {money(s.platform_retained_minor, s.currency)} · {s.period.policy_version}</p><div className="table-scroll"><table className="reports-table"><thead><tr><th>Centre</th><th>Tier</th><th>Net profit</th><th>Pool</th><th>Holders</th><th>Unallocated</th></tr></thead><tbody>{s.pools.map(p => <tr key={p.center_id}><td>{view.centers.find(c => c.id === p.center_id)?.name ?? p.center_id}</td><td>{p.pool.tier}</td><td>{money(p.net_profit_minor, s.currency)}</td><td>{money(p.pool.amount_minor, s.currency)}</td><td>{p.pool.shares.length}</td><td>{money(p.pool.unallocated_minor, s.currency)}</td></tr>)}</tbody></table></div></details>)}
  </section>
  <section className="panel"><h2>Allocation ledger</h2><p>Latest 500 entries. Reversals remain visible alongside their original accruals.</p>{view.entries.length === 0 ? <p className="empty-copy">No ledger entries yet.</p> : <div className="table-scroll"><table className="reports-table"><thead><tr><th>Holder reference</th><th>Type</th><th>Amount</th><th>Recorded</th></tr></thead><tbody>{view.entries.map(e => <tr key={e.id}><td>{e.holder_id}</td><td>{e.kind}</td><td>{money(e.amount_minor, e.currency)}</td><td>{new Date(e.created_at).toLocaleString()}</td></tr>)}</tbody></table></div>}</section>
  <FranchisePayouts session={session}/><FranchiseInputs view={view}/>
 </div>;
}
function FranchiseForm({ session, view }: {
    session: AdminSession;
    view: FranchiseWorkspace;
}) {
    const client = useQueryClient();
    const [action, setAction] = useState<string>(actions[0][0]);
    const [error, setError] = useState("");
    const [tier, setTier] = useState("MASTER");
    const [correctionOrder, setCorrectionOrder] = useState("");
    const [sourceKind, setSourceKind] = useState("CATALOG");
    const correction = action === "AMEND_PROFIT" ? view.costs.find(c => `${c.source_kind}:${c.source_id}` === correctionOrder) : undefined;
    const mutation = useMutation({ mutationFn: (input: AdminOperationInput) => submitOperation(input, session.csrf_token), onSuccess: () => { void client.invalidateQueries({ queryKey: ["operations"] }); } });
    return <form className="franchise-form" onSubmit={event => {
            event.preventDefault();
            setError("");
            const data = new FormData(event.currentTarget);
            const v = (name: string) => { const entry = data.get(name); return typeof entry === "string" ? entry.trim() : ""; };
            try {
                let target = crypto.randomUUID() as string;
                let payload: Record<string, unknown> = {};
                switch (action) {
                    case "PUBLISH_FINANCIAL_RULES":
                        target = "prd-finance-v1";
                        payload = { version: target };
                        break;
                    case "CREATE_CENTER":
                        payload = { id: target, tier, name: v("name"), postal_codes: v("postal_codes").split(",").map(s => s.trim()), ...(tier !== "MASTER" ? { parent_id: v("parent_id") } : {}) };
                        break;
                    case "UPDATE_CENTER_RADIUS":
                        target = v("center_id");
                        payload = { center_id: target, expected_revision: view.centers.find(c => c.id === target)?.revision, radius_meters: Number(v("radius_meters")) };
                        break;
                    case "GRANT_LICENSE":
                        payload = { id: target, center_id: v("center_id"), holder_id: v("holder_id"), verification_reference: v("verification_reference"), valid_from: new Date(v("valid_from")).toISOString() };
                        break;
                    case "REVOKE_LICENSE":
                        target = v("license_id");
                        payload = { license_id: target };
                        break;
                    case "RECORD_PROFIT":
                    case "AMEND_PROFIT": {
                        target = action === "AMEND_PROFIT" ? correction?.source_id ?? "" : v("order_id");
                        const kind = correction?.source_kind ?? sourceKind;
                        payload = {source_kind: kind, source_id: target, ...(kind === "CATALOG" ? {order_id: target} : {}), micro_center_id: v("micro_center_id"), evidence_reference: v("evidence_reference"), costs: Object.fromEntries(["cogs_minor", "supplier_payables_minor", "operating_expenses_minor", "delivery_subsidies_minor", "taxes_minor"].map(k => [k, moneyToMinor(v(k))])) };
                        if(action === "AMEND_PROFIT") {
                            if(correction?.source_id !== target) throw new Error("Choose the cost record to correct.");
                            payload.expected_revision = correction.revision;
                        }
                        break;
                    }
                    case "POST_DISTRIBUTION":
                        payload = { starts_at: new Date(v("starts_at")).toISOString(), ends_at: new Date(v("ends_at")).toISOString(), policy_version: "prd-finance-v1" };
                        break;
                    case "REVERSE_DISTRIBUTION":
                        target = v("batch_id");
                        payload = { batch_id: target };
                        break;
                }
                mutation.mutate({ domain: "FRANCHISE", action, target_id: target, reason: v("reason"), payload });
            }
            catch (e) {
                setError(e instanceof Error ? e.message : "Check the operation details.");
            }
        }}>
  <label>Operation<select value={action} onChange={e => { setAction(e.target.value); mutation.reset(); setError(""); }}>{actions.map(([v, label]) => <option key={v} value={v}>{label}</option>)}</select></label>
  {action === "PUBLISH_FINANCIAL_RULES" ? <p>Publish the corrected PRD baseline: supplier payable ₹106.52 for the supplied example, half-up charge rounding, and the 8% / 9% / 7% franchise pools.</p> : null}
  {action === "CREATE_CENTER" ? <><label>Centre name<input name="name" required maxLength={160}/></label><label>Tier<select value={tier} onChange={e => { setTier(e.target.value); }}><option>MASTER</option><option>MINI</option><option>MICRO</option></select></label>{tier !== "MASTER" ? <label>Parent centre<select name="parent_id" required><option value="">Choose a centre</option>{view.centers.filter(c => c.tier === (tier === "MICRO" ? "MINI" : "MASTER")).map(c => <option key={c.id} value={c.id}>{c.name}</option>)}</select></label> : null}<label>Postal codes<input name="postal_codes" required placeholder="600001, 600002"/></label></> : null}
  {action === "UPDATE_CENTER_RADIUS" ? <><label>Centre<select name="center_id" required><option value="">Choose a centre</option>{view.centers.map(c => <option key={c.id} value={c.id}>{c.name} · {c.radius_meters / 1000} km</option>)}</select></label><label>New radius in metres<input name="radius_meters" type="number" min="100" max="1000000" step="1" required/></label><p>Parent and child boundaries remain consistent. A newer approved revision requires a fresh request.</p></> : null}
  {action === "GRANT_LICENSE" ? <><label>Centre<select name="center_id" required><option value="">Choose a centre</option>{view.centers.map(c => <option key={c.id} value={c.id}>{c.name}</option>)}</select></label><label>Holder account reference<input name="holder_id" required/></label><label>Verified licence evidence reference<input name="verification_reference" required minLength={8}/></label><label>Valid from<input name="valid_from" type="datetime-local" required/></label></> : null}
  {action === "REVOKE_LICENSE" ? <label>Licence reference<input name="license_id" required/></label> : null}
  {action === "RECORD_PROFIT" || action === "AMEND_PROFIT" ? <>
    {action === "AMEND_PROFIT" ? <label>Cost record to correct<select name="order_id" required value={correctionOrder} onChange={event => {setCorrectionOrder(event.target.value);}}><option value="">Choose a cost record</option>{view.costs.map(c => <option key={`${c.source_kind}:${c.source_id}`} value={`${c.source_kind}:${c.source_id}`}>{c.source_kind} · {c.source_id} · revision {c.revision}</option>)}</select></label> : <><label>Revenue source<select value={sourceKind} onChange={event => {setSourceKind(event.target.value);}}><option value="CATALOG">Catalog order</option><option value="FOOD">Food order</option><option value="BOOKING">Service booking</option><option value="ADVERTISING">Verified advertising allocation</option></select></label><label>{sourceKind === "CATALOG" ? "Completed order reference" : sourceKind === "FOOD" ? "Completed food order reference" : sourceKind === "BOOKING" ? "Completed booking reference" : "Advertising allocation source reference"}<input name="order_id" required/></label></>}
    <label>Micro centre<select key={`centre-${correction ? `${correction.source_kind}:${correction.source_id}` : action}`} defaultValue={correction?.micro_center_id ?? ""} name="micro_center_id" required><option value="">Choose a centre</option>{view.centers.filter(c => c.tier === "MICRO").map(c => <option key={c.id} value={c.id}>{c.name}</option>)}</select></label>
    <label>Accounting evidence reference<input name="evidence_reference" required minLength={8}/></label>
    <p>Enter amounts in {session.selected_country === "NG" ? "NGN" : "INR"}. Cost categories must be disjoint; do not enter the same supplier expense twice. Corrections preserve history and require reversal of any affected posted statement.</p>
    {costFields.map(([key, label]) => <label key={`${key}-${correction ? `${correction.source_kind}:${correction.source_id}` : action}-${String(correction?.revision ?? 0)}`}>{label}<input name={key} inputMode="decimal" defaultValue={costInput(correction?.costs[key] ?? 0)} required/></label>)}
  </> : null}
  {action === "POST_DISTRIBUTION" ? <><label>Period start<input name="starts_at" type="datetime-local" required/></label><label>Period end exclusive<input name="ends_at" type="datetime-local" required/></label><p>All completed sources in this interval need verified costs and settled receipts. An overlapping posted period cannot be closed again.</p></> : null}
  {action === "REVERSE_DISTRIBUTION" ? <label>Posted statement<select name="batch_id" required><option value="">Choose a statement</option>{view.statements.filter(s => s.state === "POSTED").map(s => <option key={s.id} value={s.id}>{new Date(s.period.starts_at).toLocaleDateString()} · {s.id}</option>)}</select></label> : null}
  <label>Verified reason<textarea name="reason" required minLength={8} maxLength={500}/></label>
  <Button disabled={!session.assurance.fresh_auth || mutation.isPending || mutation.isSuccess} type="submit">{mutation.isPending ? "Submitting…" : "Request independent approval"}</Button>
  {!session.assurance.fresh_auth ? <a href="/login?reauth=mfa">Refresh MFA to submit an operation</a> : null}
  {error || mutation.error ? <p role="alert">{error || (mutation.error instanceof Error ? mutation.error.message : "The operation could not be submitted.")}</p> : null}
  {mutation.isSuccess ? <p role="status">Submitted for independent approval. <a href="/operations">Review the pending operation</a>.</p> : null}
 </form>;
}
