import {useId, useState} from "react";
import {useQuery} from "@tanstack/react-query";
import {APIError, type AdminSession} from "../api/client";
import {getAdvertisingZeroCash} from "../api/advertising";
import {allows} from "../components/governed-form";
import {Button} from "../components/button";
import {CashReconciliationForm, NettingHistory, cashDateFormat, displayCash} from "./advertising-cash-receipts";
import {AdvertisingGeographicRevenue} from "./advertising-geography";

export function AdvertisingZeroCash({session}: {session: AdminSession}) {
  const title = useId();
  const [cursors, setCursors] = useState([""]);
  const [selected, setSelected] = useState<{id: string; view: "history" | "geography"} | null>(null);
  const [proposalPending, setProposalPending] = useState(false), [geographyPending, setGeographyPending] = useState(false);
  const before = cursors.at(-1) ?? "", allowed = allows(session, "PROGRAM_SETUP", "READ"), locked = proposalPending || geographyPending;
  const query = useQuery({queryKey: ["admin", "advertising", "zero-cash", session.subject_id, session.selected_country, before],
    queryFn: ({signal}) => getAdvertisingZeroCash(before, signal), enabled: allowed, retry: false});
  const current = query.isError ? undefined : query.data, next = current?.next_before_change_id;
  const absent = query.error instanceof APIError && query.error.status === 404;
  const visible = selected && (geographyPending || current?.items.some(item => item.change_id === selected.id));
  if (!allowed) return null;
  return <section className="panel management-section" aria-labelledby={title}>
    <div className="section-heading"><div><h2 id={title}>No-transfer advertising settlements</h2>
      <p>Publisher earnings fully offset by earlier corrections. These records show no bank deposit or debit.</p></div>
      {!absent && <Button variant="secondary" disabled={query.isFetching || locked} onClick={() => {void query.refetch();}}>Refresh no-transfer settlements</Button>}
    </div>
    {query.isPending && <p role="status">Loading no-transfer settlements…</p>}
    {absent && <p>No-transfer settlement history is unavailable in this environment.</p>}
    {query.isError && !absent && <p role="alert">No-transfer settlements could not be verified. Refresh to check again.</p>}
    {current && (current.items.length ? <ol className="zero-cash-list">{current.items.map(item => <li key={item.change_id}>
      <div className="section-heading"><strong>No bank transfer</strong><span>{item.provider} · {item.currency}</span></div>
      <dl><div><dt>Cash received</dt><dd>{displayCash(item.cash_amount_minor, item.currency)}</dd></div>
        <div><dt>Gross accounting earnings</dt><dd><strong>{displayCash(item.gross_amount_minor, item.currency)}</strong></dd></div>
        <div><dt>Remaining accounting balance</dt><dd>{displayCash(item.remaining_amount_minor, item.currency)}</dd></div>
        <div><dt>Publisher finalized</dt><dd><time dateTime={item.finalized_at}>{cashDateFormat.format(new Date(item.finalized_at))}</time></dd></div>
        <div><dt>No-transfer confirmed</dt><dd><time dateTime={item.confirmed_at}>{cashDateFormat.format(new Date(item.confirmed_at))}</time></dd></div>
        <div><dt>Recorded</dt><dd><time dateTime={item.recorded_at}>{cashDateFormat.format(new Date(item.recorded_at))}</time></dd></div>
        <div className="zero-cash-reference"><dt>Settlement</dt><dd><code>{item.change_id}</code></dd></div>
      </dl>
      <div className="pagination"><Button variant="secondary" disabled={locked} aria-expanded={selected?.id === item.change_id && selected.view === "history"} onClick={() => {setSelected({id: item.change_id, view: "history"});}}>View settlement recoveries</Button>
        <Button variant="secondary" disabled={locked} aria-expanded={selected?.id === item.change_id && selected.view === "geography"} onClick={() => {setSelected({id: item.change_id, view: "geography"});}}>View settlement geography</Button></div>
    </li>)}</ol> : <p>No final no-transfer settlements have been recorded.</p>)}
    {(before || next) && <div className="pagination">
      <Button variant="secondary" disabled={!before || query.isFetching || locked} onClick={() => {setSelected(null); setCursors(old => old.slice(0, -1));}}>Previous no-transfer settlements</Button>
      <Button variant="secondary" disabled={!next || cursors.includes(next) || query.isFetching || locked} onClick={() => {if (next) {setSelected(null); setCursors(old => [...old, next]);}}}>Older no-transfer settlements</Button>
    </div>}
    {visible && selected.view === "history" && <NettingHistory key={selected.id} session={session} receipt={selected.id}/>}
    {visible && selected.view === "geography" && <AdvertisingGeographicRevenue key={`${session.subject_id}:${session.selected_country}:${selected.id}`} session={session} original={selected.id} onPending={setGeographyPending}/>}
    <CashReconciliationForm session={session} configured={current?.configured === true} zeroCash onPending={setProposalPending}/>
  </section>;
}
