import {useState} from "react";
import {useQuery} from "@tanstack/react-query";

import {APIError, type AdminSession} from "../api/client";
import {isCurrentVendorBankProposal, listVendorBankProposals} from "../api/vendor-bank-replacement";
import {Button} from "./button";

export function VendorBankQueue({session, busy, onPreview}: {session: AdminSession; busy: boolean; onPreview: (id: string) => void}) {
  const [cursors, setCursors] = useState([""]);
  const cursor = cursors.at(-1) ?? "";
  const query = useQuery({
    queryKey: ["admin", "vendor-bank-queue", session.subject_id, session.selected_country, session.assurance.auth_time, session.policy_revision, session.global_policy_revision, cursor],
    queryFn: ({signal}) => listVendorBankProposals(cursor, signal), retry: false, gcTime: 0,
  });
  const page = query.isError ? undefined : query.data;
  const next = page?.next_cursor;
  const repeated = next !== undefined && cursors.includes(next);
  return <section className="panel management-section" aria-labelledby="vendor-bank-queue-title">
    <div className="section-heading">
      <div><h2 id="vendor-bank-queue-title">Pending replacement proposals</h2><p>Review a vendor-submitted proposal for India before requesting independent approval.</p></div>
      <Button type="button" variant="secondary" disabled={query.isFetching || busy} onClick={() => {void query.refetch();}}>Refresh queue</Button>
    </div>
    {query.isPending && <p role="status">Loading pending replacement proposals…</p>}
    {query.isError && <p>{query.error instanceof APIError && query.error.status === 404
      ? "The pending queue is unavailable in this workspace. An exact proposal lookup is available below."
      : "Pending proposals could not be loaded. Refresh the queue or use the exact proposal lookup below."}</p>}
    {page?.items.length === 0 && <p>No pending vendor bank replacements on this page.</p>}
    {page && page.items.length > 0 && <div className="table-scroll" tabIndex={0} aria-label="Scrollable pending vendor bank replacement proposals">
      <table className="reports-table" aria-label="Pending vendor bank replacement proposals">
        <thead><tr><th scope="col">Vendor</th><th scope="col">Proposed bank account</th><th scope="col">Application revision</th><th scope="col">Review</th></tr></thead>
        <tbody>{page.items.map(item => <tr key={item.id}>
          <th scope="row"><code>{item.vendor_id}</code></th>
          <td>Ending in {item.candidate_last4}</td>
          <td>{item.expected_application_revision}{!isCurrentVendorBankProposal(item) && " · Current revision differs"}</td>
          <td><Button type="button" variant="quiet" disabled={busy} aria-label={`Review proposal ${item.id}`} onClick={() => {onPreview(item.id);}}>Review</Button></td>
        </tr>)}</tbody>
      </table>
    </div>}
    {(next !== undefined || cursors.length > 1) && <div className="pagination">
      <Button type="button" variant="secondary" disabled={query.isFetching || busy || cursors.length === 1} onClick={() => {setCursors(previous => previous.slice(0, -1));}}>Previous proposals</Button>
      <Button type="button" variant="secondary" disabled={query.isFetching || busy || !next || repeated} onClick={() => {if (next && !repeated) setCursors(previous => [...previous, next]);}}>Next proposals</Button>
    </div>}
    {repeated && <p role="alert">The next page could not be verified. Refresh the queue to try again.</p>}
  </section>;
}
