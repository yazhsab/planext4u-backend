import {useState} from "react";
import {useQuery} from "@tanstack/react-query";
import {ClipboardCheck, LockKeyhole, RefreshCw} from "lucide-react";
import {type AdminSession} from "../api/client";
import {getFacilityStock, type Facility} from "../api/facilities";
import {getFacilityCycleCounts} from "../api/facility-cycle-counts";
import {Button} from "../components/button";
import {field, GovernedForm} from "../components/governed-form";
import {StatePanel} from "../components/state-panel";

type ShelfStock = {variant_id: string; available_quantity: number; revision: number; reconciled: boolean};

export function FacilityCycleCounts({session, facility}: {session: AdminSession; facility: Facility}) {
  return <ScopedCycleCounts key={`${session.selected_country}:${facility.id}:${String(facility.revision)}`} session={session} facility={facility}/>;
}
function ScopedCycleCounts({session, facility}: {session: AdminSession; facility: Facility}) {
  const [cursors, setCursors] = useState([0]);
  const [stockCursors, setStockCursors] = useState([""]);
  const cursor = cursors[cursors.length - 1] ?? 0, allowed = session.capabilities.includes("admin.country.manage");
  const stockCursor = stockCursors[stockCursors.length - 1] ?? "";
  const stock = useQuery({queryKey: ["facility-count-stock", session.selected_country, facility.id, stockCursor], queryFn: ({signal}) => getFacilityStock(facility.id, stockCursor, signal), enabled: allowed});
  const history = useQuery({queryKey: ["facility-cycle-counts", session.selected_country, facility.id, cursor], queryFn: ({signal}) => getFacilityCycleCounts(facility.id, cursor, signal), enabled: allowed});
  if (!allowed) return <StatePanel icon={LockKeyhole} title="Physical count access restricted" message="Facility count records are not available for your role."/>;
  if (stock.isPending || history.isPending) return <StatePanel icon={ClipboardCheck} title="Loading physical counts" message="Checking current shelf stock and independently reviewed count records."/>;
  if (stock.isError || history.isError) return <StatePanel icon={ClipboardCheck} title="Physical counts unavailable" message="The current stock snapshot or count history could not be verified." actionLabel="Retry physical counts" onAction={() => {void stock.refetch(); void history.refetch();}}/>;
  return <section className="panel">
    <div className="page-header"><div><p className="eyebrow">Physical stock control</p><h2>Cycle counts at {facility.name}</h2></div>
      <Button variant="secondary" onClick={() => {void stock.refetch(); void history.refetch();}}><RefreshCw size={16}/>Refresh count snapshot</Button></div>
    <p>Count only segregated, unallocated shelf units. Exclude units reserved or committed to customer orders; their custody remains unchanged.</p>
    <p>A separate reviewer approves each count sheet. A stock movement after the observation requires a fresh count. Differences are recorded in the stock journal.</p>
    {stock.data.items.some(s => !s.reconciled) ? <p role="alert">Some book balances need ledger review. Those variants cannot be reconciled with a physical count.</p> : null}
    {stock.data.items.some(s => s.reconciled) ? <CountForm key={stock.data.items.map(s => `${s.variant_id}:${String(s.revision)}`).join("|")} session={session} facility={facility} stock={stock.data.items}/> : <p className="empty-copy">No reconciled stock variants are available for a physical count.</p>}
    {stock.data.has_more ? <p role="status">Additional variants are on the next page. Each count sheet can include up to 100 variants from its current snapshot.</p> : null}
    <div className="pagination"><Button variant="secondary" disabled={stockCursors.length === 1} onClick={() => {setStockCursors(c => c.slice(0, -1));}}>Previous count variants</Button>
      <Button variant="secondary" disabled={!stock.data.next_cursor} onClick={() => {if (stock.data.next_cursor) setStockCursors(c => [...c, stock.data.next_cursor ?? ""]);}}>Next count variants</Button></div>
    <h3>Reviewed count sheets</h3>
    {history.data.items.length ? <div className="table-scroll"><table className="reports-table">
      <thead><tr><th>Observed</th><th>Count sheet</th><th>Recorded quantities</th><th>Review</th></tr></thead>
      <tbody>{history.data.items.map(count => <tr key={count.id}>
        <td>{new Date(count.observed_at).toLocaleString()}</td><td>{count.reference}<br/><small>Evidence: {count.evidence_reference}</small></td>
        <td>{count.lines.map(line => <p key={line.variant_id}><small>{line.variant_id}</small><br/>{line.previous_quantity} → {line.counted_quantity} units · {line.delta > 0 ? "+" : ""}{line.delta} difference</p>)}</td>
        <td>{count.reason}<br/><small>Independently approved · facility revision {count.expected_facility_revision}</small></td>
      </tr>)}</tbody>
    </table></div> : <p className="empty-copy">No independently reviewed cycle counts yet.</p>}
    <div className="pagination"><Button variant="secondary" disabled={cursors.length === 1} onClick={() => {setCursors(c => c.slice(0, -1));}}>Newer count sheets</Button>
      <Button variant="secondary" disabled={!history.data.next_cursor} onClick={() => {if (history.data.next_cursor) setCursors(c => [...c, history.data.next_cursor ?? 0]);}}>Older count sheets</Button></div>
  </section>;
}
function CountForm({session, facility, stock}: {session: AdminSession; facility: Facility; stock: ShelfStock[]}) {
  const [lines, setLines] = useState([0]), [next, setNext] = useState(1);
  return <GovernedForm session={session} label="Request physical count reconciliation" section="FOUNDATION_TOOLS" permission="PUBLISH" build={data => {
    if (!data.has("unallocated_only")) throw new Error("Confirm that the count excludes reserved and committed customer units.");
    const variants = data.getAll("variant_id"), quantities = data.getAll("counted_quantity");
    const observed = new Date(field(data, "observed_at")), now = Date.now();
    if (!Number.isFinite(observed.getTime()) || observed.getTime() > now || observed.getTime() < now - 86_400_000) throw new Error("Enter the actual count time within the past 24 hours.");
    const items = variants.map((value, index) => {
      const id = typeof value === "string" ? value : "", source = stock.find(s => s.variant_id === id), raw = quantities[index], text = typeof raw === "string" ? raw.trim() : "", quantity = Number(text);
      if (!source?.reconciled) throw new Error("Choose a variant with a reconciled current stock snapshot.");
      if (!/^\d+$/.test(text) || !Number.isSafeInteger(quantity) || quantity < 0 || quantity > 2_147_483_647) throw new Error("Enter a whole observed shelf quantity between 0 and 2,147,483,647.");
      return {variant_id: id, expected_revision: source.revision, counted_available_quantity: quantity};
    });
    if (!items.length || items.length > 100 || new Set(items.map(i => i.variant_id)).size !== items.length) throw new Error("Use one count line for each selected variant, up to 100 lines.");
    return {domain: "COUNTRY", action: "RECONCILE_FACILITY_STOCK", target_id: facility.id, payload: {reference: field(data, "reference"), evidence_reference: field(data, "evidence_reference"), observed_at: observed.toISOString(), count_scope: "UNALLOCATED_SHELF", expected_facility_revision: facility.revision, lines: items}};
  }}>
    <label>Physical count sheet reference<input name="reference" required minLength={8} maxLength={160}/></label>
    <label>Reviewed count evidence reference<input name="evidence_reference" required minLength={8} maxLength={160}/></label>
    <label>Actual shelf count time<input name="observed_at" type="datetime-local" step="1" required/></label>
    <fieldset className="attribute-editor"><legend>Observed shelf quantities</legend>
      {lines.map((id, index) => <div className="attribute-row" key={id}>
        <label>Counted variant {index + 1}<select name="variant_id" required defaultValue=""><option value="">Choose from the current stock snapshot</option>{stock.map(s => <option key={s.variant_id} value={s.variant_id} disabled={!s.reconciled}>{s.variant_id} · {s.reconciled ? `${String(s.available_quantity)} book units · revision ${String(s.revision)}` : "Ledger review required"}</option>)}</select></label>
        <label>Observed unallocated units {index + 1}<input name="counted_quantity" type="number" min={0} max={2_147_483_647} step={1} required/></label>
        <Button variant="quiet" type="button" disabled={lines.length === 1} onClick={() => {setLines(v => v.filter(i => i !== id));}}>Remove count line {index + 1}</Button>
      </div>)}
      <Button type="button" variant="secondary" disabled={lines.length >= 100} onClick={() => {setLines(v => [...v, next]); setNext(n => n + 1);}}>Add count line</Button>
    </fieldset>
    <label className="checkbox-label"><input name="unallocated_only" type="checkbox" required/>I counted only segregated, unallocated shelf units.</label>
  </GovernedForm>;
}
