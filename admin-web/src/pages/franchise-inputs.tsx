import type {FranchiseWorkspace} from "../api/client";

export function FranchiseInputs({view}: {view: FranchiseWorkspace}) {
  return <>
    <section className="panel">
      <h2>Verified licences</h2>
      <p>Latest 1,000 licences. Eligibility is evaluated at the exclusive end of each profit period.</p>
      {view.licenses.length === 0 ? <p className="empty-copy">No licences have been approved.</p> :
        <div className="table-scroll"><table className="reports-table">
          <thead><tr><th>Licence reference</th><th>Centre</th><th>Holder reference</th><th>Valid from</th><th>Valid until</th></tr></thead>
          <tbody>{view.licenses.map(license => <tr key={license.id}>
            <td>{license.id}</td>
            <td>{view.centers.find(c => c.id === license.center_id)?.name ?? license.center_id}</td>
            <td>{license.holder_id}</td>
            <td>{new Date(license.valid_from).toLocaleString()}</td>
            <td>{license.valid_until ? new Date(license.valid_until).toLocaleString() : "No end date"}</td>
          </tr>)}</tbody>
        </table></div>}
    </section>
    <section className="panel">
      <h2>Approved cost records</h2>
      <p>Latest 100 accounting inputs. Revenue comes from completed catalog, food and service bookings with verified payment receipts.</p>
      {view.costs.length === 0 ? <p className="empty-copy">No order costs have been approved.</p> :
        <div className="table-scroll"><table className="reports-table">
          <thead><tr><th>Revenue source</th><th>Source reference</th><th>Revision</th><th>Micro centre</th><th>Evidence reference</th><th>Recognized</th></tr></thead>
          <tbody>{view.costs.map(record => <tr key={`${record.source_kind}:${record.source_id}`}>
            <td>{record.source_kind}</td><td>{record.source_id}</td><td>{record.revision}</td>
            <td>{view.centers.find(c => c.id === record.micro_center_id)?.name ?? record.micro_center_id}</td>
            <td>{record.evidence_reference}</td><td>{new Date(record.recognized_at).toLocaleString()}</td>
          </tr>)}</tbody>
        </table></div>}
    </section>
  </>;
}
