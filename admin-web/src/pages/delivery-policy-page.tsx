import {useState} from "react";
import {useQuery} from "@tanstack/react-query";
import {Link, useOutletContext} from "react-router";
import {Bike, LockKeyhole, RefreshCw} from "lucide-react";
import {type AdminSession} from "../api/client";
import {getDeliveryPolicy, type DeliveryPolicy} from "../api/delivery-policy";
import {Button} from "../components/button";
import {StatePanel} from "../components/state-panel";
import {field, GovernedForm, integerField} from "../components/governed-form";
import {franchiseMoney, minorToInput, moneyToMinor} from "./franchise-money";

export function DeliveryPolicyPage() {
  const session = useOutletContext<AdminSession>();
  return <CountryDeliveryPolicy key={session.selected_country} session={session}/>;
}

function CountryDeliveryPolicy({session}: {session: AdminSession}) {
  const [selected, setSelected] = useState("");
  const allowed = session.capabilities.includes("admin.settlement.manage");
  const query = useQuery({
    queryKey: ["delivery-policy", session.selected_country],
    queryFn: ({signal}) => getDeliveryPolicy(signal), enabled: allowed,
  });
  if (!allowed) return <StatePanel icon={LockKeyhole} title="Access restricted" message="Delivery earning policies are not available for your role."/>;
  if (query.isPending) return <StatePanel icon={Bike} title="Loading delivery policies" message="Checking agreed rider earnings and the warehouse dispatch queue."/>;
  if (query.isError) return <StatePanel icon={Bike} title="Delivery policies unavailable" message="Dispatch policies could not be verified." actionLabel="Try again" onAction={() => {void query.refetch();}}/>;
  const view = query.data;
  const policy = selected === "new" ? undefined : view.policies.find(p => p.id === selected) ?? view.policies[0];
  return <div className="page-stack management-workspace">
    <header className="page-header">
      <div><p className="eyebrow">Integration hub</p><h1>Warehouse dispatch and rider earnings</h1>
        <p className="page-intro">Explicit rider tariffs, secure delivery codes and source-backed automatic dispatch.</p>
        <Link to="/settlements">Back to vendor and rider payouts</Link>
      </div>
      <Button variant="secondary" onClick={() => {void query.refetch();}}><RefreshCw size={16}/>Refresh</Button>
    </header>
    <section className="panel">
      <h2>Agreed delivery tariffs</h2>
      <p>Automatic dispatch requires an enabled tariff, a stocked facility, an eligible dedicated rider and configured secure notification channels. Missing setup keeps the order under review.</p>
      {view.policies.length ? <div className="table-scroll"><table className="reports-table">
        <thead><tr><th>Currency</th><th>Base earning</th><th>Per kilometre</th><th>Maximum</th><th>Status</th></tr></thead>
        <tbody>{view.policies.map(p => <tr key={p.id}>
          <td>{p.currency} · revision {p.revision}</td><td>{franchiseMoney(p.base_earning_minor, p.currency)}</td>
          <td>{franchiseMoney(p.per_km_minor, p.currency)}</td><td>{franchiseMoney(p.maximum_earning_minor, p.currency)}</td>
          <td>{p.enabled ? "Enabled" : "Paused"}</td>
        </tr>)}</tbody>
      </table></div> : <p className="empty-copy">No automatic delivery tariffs have been approved.</p>}
      <h3>Request a tariff decision</h3>
      <p>Gross earning equals the base amount plus the distance rate, rounded up to whole minor units. Routes above the approved maximum remain under review. Accepted tasks retain their original tariff.</p>
      <label>Policy to manage<select value={policy?.id ?? "new"} onChange={e => {setSelected(e.target.value);}}>
        <option value="new">New currency policy</option>
        {view.policies.map(p => <option key={p.id} value={p.id}>{p.currency} · revision {p.revision}</option>)}
      </select></label>
      <TariffForm key={`${policy?.id ?? "new"}:${String(policy?.revision ?? 0)}`} session={session} policy={policy}/>
    </section>
    <section className="panel">
      <h2>Recent dispatch work</h2><p>Latest 500 source jobs. Delivery codes and encrypted key material are available only through their authorized customer flow.</p>
      {view.jobs.length ? <div className="table-scroll"><table className="reports-table">
        <thead><tr><th>Order</th><th>State</th><th>Setup review</th><th>Attempts</th><th>Last updated</th></tr></thead>
        <tbody>{view.jobs.map(j => <tr key={j.id}>
          <td>#{j.order_id.slice(0, 8).toUpperCase()}</td><td>{j.state.replaceAll("_", " ")}</td>
          <td>{j.setup_reason?.replaceAll("_", " ") ?? "—"}</td><td>{j.attempts}</td><td>{new Date(j.updated_at).toLocaleString()}</td>
        </tr>)}</tbody>
      </table></div> : <p className="empty-copy">No warehouse dispatch work yet.</p>}
      {view.has_more ? <p role="status">This bounded overview has additional records beyond those shown.</p> : null}
    </section>
  </div>;
}

function TariffForm({session, policy}: {session: AdminSession; policy?: DeliveryPolicy}) {
  return <GovernedForm session={session} label="Approve warehouse delivery tariff" section="INTEGRATION_HUB" permission="PUBLISH" build={data => {
    const base = moneyToMinor(field(data, "base"));
    const perKM = moneyToMinor(field(data, "per_km"));
    const maximum = moneyToMinor(field(data, "maximum"));
    if (base + perKM === 0 || maximum < base || maximum < 1) throw new Error("Enter a positive earning tariff and a maximum at least equal to the base amount.");
    const minutes = integerField(data, "validity");
    if (minutes < 5 || minutes > 1440) throw new Error("Delivery code validity must be between 5 and 1,440 minutes.");
    return {
      domain: "SETTLEMENT", action: "SET_QCOMMERCE_DISPATCH_POLICY", target_id: policy?.id ?? crypto.randomUUID(),
      payload: {expected_revision: policy?.revision ?? 0, currency: field(data, "currency").toUpperCase(),
        enabled: data.has("enabled"), base_earning_minor: base, per_km_minor: perKM,
        maximum_earning_minor: maximum, otp_ttl_seconds: minutes * 60},
    };
  }}>
    <label>Tariff currency<input name="currency" required minLength={3} maxLength={3} pattern="[A-Za-z]{3}" defaultValue={policy?.currency} readOnly={!!policy}/></label>
    <label>Base rider earning<input name="base" inputMode="decimal" required defaultValue={policy ? minorToInput(policy.base_earning_minor) : ""}/></label>
    <label>Rider earning per kilometre<input name="per_km" inputMode="decimal" required defaultValue={policy ? minorToInput(policy.per_km_minor) : ""}/></label>
    <label>Maximum gross rider earning<input name="maximum" inputMode="decimal" required defaultValue={policy ? minorToInput(policy.maximum_earning_minor) : ""}/></label>
    <label>Delivery code validity in minutes<input name="validity" type="number" min={5} max={1440} step={1} required defaultValue={policy ? policy.otp_ttl_seconds / 60 : ""}/></label>
    <label className="checkbox-label"><input name="enabled" type="checkbox" defaultChecked={policy?.enabled ?? false}/>Enable this tariff for automatic warehouse dispatch</label>
  </GovernedForm>;
}
