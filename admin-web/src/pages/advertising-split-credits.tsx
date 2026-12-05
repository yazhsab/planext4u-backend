import {useId, useState} from "react";
import {useQuery} from "@tanstack/react-query";
import {APIError, type AdminSession} from "../api/client";
import {getAdvertisingSplitBankCredits, getAdvertisingSplitCredits} from "../api/advertising";
import {allows} from "../components/governed-form";
import {Button} from "../components/button";
import {CashReconciliationForm, NettingHistory, cashDateFormat, displayCash} from "./advertising-cash-receipts";
import {AdvertisingGeographicRevenue} from "./advertising-geography";
import {AdvertisingSplitDebits} from "./advertising-split-debits";

export function AdvertisingSplitCredits({session}: {session: AdminSession}) {
  const title = useId();
  const [cursors, setCursors] = useState([""]);
  const [selected, setSelected] = useState<{id: string; view: "credits" | "history" | "geography" | "debits"} | null>(null);
  const [proposalPending, setProposalPending] = useState(false), [geographyPending, setGeographyPending] = useState(false);
  const [debitPending, setDebitPending] = useState(false);
  const before = cursors.at(-1) ?? "", allowed = allows(session, "PROGRAM_SETUP", "READ"), locked = proposalPending || geographyPending || debitPending;
  const query = useQuery({queryKey: ["admin", "advertising", "split-credits", session.subject_id, session.selected_country, before],
    queryFn: ({signal}) => getAdvertisingSplitCredits(before, signal), enabled: allowed, retry: false});
  const current = query.isError ? undefined : query.data, next = current?.next_before_change_id;
  const absent = query.error instanceof APIError && query.error.status === 404;
  const selectedSettlement = current?.items.find(item => item.change_id === selected?.id);
  const visible = selected && (geographyPending || debitPending || current?.items.some(item => item.change_id === selected.id));
  if (!allowed) return null;
  return <section className="panel management-section" aria-labelledby={title}>
    <div className="section-heading"><div><h2 id={title}>Split-credit advertising settlements</h2>
      <p>One publisher remittance received through multiple bank credits. Actual cash and accounting earnings are shown separately.</p></div>
      {!absent && <Button variant="secondary" disabled={query.isFetching || locked} onClick={() => {void query.refetch();}}>Refresh split-credit settlements</Button>}
    </div>
    {query.isPending && <p role="status">Loading split-credit settlements…</p>}
    {absent && <p>Split-credit history is unavailable in this environment.</p>}
    {query.isError && !absent && <p role="alert">Split-credit settlements could not be verified. Refresh to check again.</p>}
    {current && (current.items.length ? <ol className="zero-cash-list">{current.items.map(item => <li key={item.change_id}>
      <div className="section-heading"><strong>{item.credit_count} verified bank credits</strong><span>{item.provider} · {item.currency}</span></div>
      <dl><div><dt>Cash received</dt><dd><strong>{displayCash(item.cash_amount_minor, item.currency)}</strong></dd></div>
        <div><dt>Gross accounting earnings</dt><dd>{displayCash(item.gross_amount_minor, item.currency)}</dd></div>
        <div><dt>Remaining accounting balance</dt><dd>{displayCash(item.remaining_amount_minor, item.currency)}</dd></div>
        <div><dt>Publisher finalized</dt><dd><time dateTime={item.finalized_at}>{cashDateFormat.format(new Date(item.finalized_at))}</time></dd></div>
        <div><dt>Complete credit set confirmed</dt><dd><time dateTime={item.confirmed_at}>{cashDateFormat.format(new Date(item.confirmed_at))}</time></dd></div>
        <div><dt>Recorded</dt><dd><time dateTime={item.recorded_at}>{cashDateFormat.format(new Date(item.recorded_at))}</time></dd></div>
        <div className="zero-cash-reference"><dt>Settlement</dt><dd><code>{item.change_id}</code></dd></div>
      </dl>
      <div className="pagination">{([["credits", "View actual bank credits"], ["debits", "View physical debit corrections"], ["history", "View split-settlement recoveries"], ["geography", "View split-settlement geography"]] as const).map(([view, label]) =>
        <Button key={view} variant="secondary" disabled={locked} aria-expanded={selected?.id === item.change_id && selected.view === view} onClick={() => {setSelected({id: item.change_id, view});}}>{label}</Button>)}
      </div>
    </li>)}</ol> : <p>No final split-credit settlements have been recorded.</p>)}
    {(before || next) && <div className="pagination">
      <Button variant="secondary" disabled={!before || query.isFetching || locked} onClick={() => {setSelected(null); setCursors(old => old.slice(0, -1));}}>Previous split-credit settlements</Button>
      <Button variant="secondary" disabled={!next || cursors.includes(next) || query.isFetching || locked} onClick={() => {if (next) {setSelected(null); setCursors(old => [...old, next]);}}}>Older split-credit settlements</Button>
    </div>}
    {visible && selected.view === "credits" && <ActualSplitCredits key={selected.id} session={session} settlement={selected.id} expectedCash={selectedSettlement?.cash_amount_minor} expectedCount={selectedSettlement?.credit_count}/>}
    {visible && selected.view === "history" && <NettingHistory key={selected.id} session={session} receipt={selected.id}/>}
    {visible && selected.view === "debits" && <AdvertisingSplitDebits key={selected.id} session={session} original={selected.id} onPending={setDebitPending}/>}
    {visible && selected.view === "geography" && <AdvertisingGeographicRevenue key={`${session.subject_id}:${session.selected_country}:${selected.id}`} session={session} original={selected.id} onPending={setGeographyPending}/>}
    <CashReconciliationForm session={session} configured={current?.configured === true} splitCredits onPending={setProposalPending}/>
  </section>;
}

function ActualSplitCredits({session, settlement, expectedCash, expectedCount}: {session: AdminSession; settlement: string; expectedCash?: string; expectedCount?: number}) {
  const title = useId(), [cursors, setCursors] = useState([""]);
  const before = cursors.at(-1) ?? "";
  const query = useQuery({queryKey: ["admin", "advertising", "split-bank-credits", session.subject_id, session.selected_country, settlement, before],
    queryFn: ({signal}) => getAdvertisingSplitBankCredits(settlement, before, signal), retry: false});
  const data = query.isError ? undefined : query.data, next = data?.next_before_id;
  // A response for a different settlement must never be shown as this credit set.
  const matched = data !== undefined && expectedCash !== undefined && expectedCount !== undefined &&
    new Set(data.items.map(item => item.id)).size === data.items.length &&
    data.items.every(item => item.settlement_change_id === settlement && BigInt(item.amount_minor) <= BigInt(expectedCash)) &&
    (before !== "" || data.next_before_id !== undefined || data.items.length === expectedCount && data.items.reduce((sum, item) => sum + BigInt(item.amount_minor), 0n) === BigInt(expectedCash));
  return <section aria-labelledby={title} className="management-section">
    <div className="section-heading"><h3 id={title}>Actual bank credits</h3><Button variant="secondary" disabled={query.isFetching} onClick={() => {void query.refetch();}}>Refresh actual bank credits</Button></div>
    <p>Each entry represents one settled bank credit. Provider and bank reference IDs remain private.</p>
    {query.isPending && <p role="status">Loading verified bank credits…</p>}
    {(query.isError || data && !matched) && <p role="alert">The bank-credit inventory could not be verified. Refresh to check again.</p>}
    {data && matched && (data.items.length ? <ol className="zero-cash-list">{data.items.map(item => <li key={item.id}><dl>
      <div><dt>Settled credit</dt><dd><strong>{displayCash(item.amount_minor, item.currency)}</strong></dd></div>
      <div><dt>Settled</dt><dd><time dateTime={item.settled_at}>{cashDateFormat.format(new Date(item.settled_at))}</time></dd></div>
      <div className="zero-cash-reference"><dt>Credit record</dt><dd><code>{item.id}</code></dd></div>
    </dl></li>)}</ol> : <p>No bank credits are available in this page.</p>)}
    {(before || next) && <div className="pagination">
      <Button variant="secondary" disabled={!before || query.isFetching} onClick={() => {setCursors(old => old.slice(0, -1));}}>Previous bank credits</Button>
      <Button variant="secondary" disabled={!next || cursors.includes(next) || query.isFetching || !matched} onClick={() => {if (next) setCursors(old => [...old, next]);}}>Older bank credits</Button>
    </div>}
  </section>;
}
