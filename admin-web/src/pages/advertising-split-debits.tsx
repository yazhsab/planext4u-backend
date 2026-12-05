import {useId, useState} from "react";
import {useQuery} from "@tanstack/react-query";
import {APIError, type AdminSession} from "../api/client";
import {getAdvertisingSplitDebits} from "../api/advertising";
import {Button} from "../components/button";
import {CashReconciliationForm, cashDateFormat, displayCash} from "./advertising-cash-receipts";

export function AdvertisingSplitDebits({session, original, onPending}: {session: AdminSession; original: string; onPending: (pending: boolean) => void}) {
  const title = useId(), [cursors, setCursors] = useState([""]), [pending, setPending] = useState(false);
  const before = cursors.at(-1) ?? "";
  const query = useQuery({queryKey: ["admin", "advertising", "split-debits", session.subject_id, session.selected_country, original, before],
    queryFn: ({signal}) => getAdvertisingSplitDebits(original, before, signal), retry: false});
  const current = query.isError ? undefined : query.data, next = current?.next_before_change_id;
  const verified = (() => {
    if (!current) return undefined;
    if (new Set(current.items.map(item => item.change_id)).size !== current.items.length || current.items.some(item => item.original_change_id !== original)) return undefined;
    return current;
  })();
  const matched = verified !== undefined;
  const absent = query.error instanceof APIError && query.error.status === 404;
  return <section aria-labelledby={title} className="management-section">
    <div className="section-heading"><div><h3 id={title}>Physical split-credit debit corrections</h3>
      <p>Each entry records money debited from one original bank credit. Recoveries through later settlements are listed in the separate recovery history.</p></div>
      <Button variant="secondary" disabled={query.isFetching || pending} onClick={() => {void query.refetch();}}>Refresh physical debit corrections</Button>
    </div>
    {query.isPending && <p role="status">Loading physical debit corrections…</p>}
    {absent && <p role="status">Physical debit history is unavailable for this settlement.</p>}
    {(query.isError && !absent || current && !matched) && <p role="alert">Physical debit corrections could not be verified. Refresh to check again.</p>}
    {current && matched && (current.items.length ? <ol className="zero-cash-list">{current.items.map(item => <li key={item.change_id}><dl>
      <div><dt>Cash debited</dt><dd><strong>{displayCash(item.amount_minor, item.currency)}</strong></dd></div>
      <div><dt>Publisher finalized</dt><dd><time dateTime={item.finalized_at}>{cashDateFormat.format(new Date(item.finalized_at))}</time></dd></div>
      <div><dt>Bank debit settled</dt><dd><time dateTime={item.settled_at}>{cashDateFormat.format(new Date(item.settled_at))}</time></dd></div>
      <div><dt>Recorded</dt><dd><time dateTime={item.recorded_at}>{cashDateFormat.format(new Date(item.recorded_at))}</time></dd></div>
      <div className="zero-cash-reference"><dt>Original credit record</dt><dd><code>{item.original_credit_id}</code></dd></div>
      <div className="zero-cash-reference"><dt>Correction</dt><dd><code>{item.change_id}</code></dd></div>
    </dl></li>)}</ol> : <p>No physical bank debits have been recorded for this split settlement.</p>)}
    {(before || next) && <div className="pagination">
      <Button variant="secondary" disabled={!before || query.isFetching || pending} onClick={() => {setCursors(old => old.slice(0, -1));}}>Previous physical debit corrections</Button>
      <Button variant="secondary" disabled={!next || cursors.includes(next) || query.isFetching || pending || !matched} onClick={() => {if (next) setCursors(old => [...old, next]);}}>Older physical debit corrections</Button>
    </div>}
    <CashReconciliationForm session={session} originalChangeID={original} splitDebit configured={verified?.configured ?? false} onPending={value => {setPending(value); onPending(value);}}/>
  </section>;
}
