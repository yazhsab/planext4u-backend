import {useState} from "react";
import {useMutation, useQuery, useQueryClient} from "@tanstack/react-query";
import {getFranchisePayouts, submitOperation, type AdminSession, type AdminOperationInput} from "../api/client";
import {Button} from "../components/button";
import {franchiseMoney as money, moneyToMinor} from "./franchise-money";

const payoutLabels: Record<string, string> = {
  QUEUED: "Queued", DISPATCHING: "Sending to provider", UNKNOWN: "Confirmation needed",
  PENDING: "Awaiting bank confirmation", PAID: "Bank confirmed", FAILED: "Failed",
  CANCELLED: "Cancelled", REQUIRES_REVIEW: "Review required",
};
function field(data: FormData, name: string): string {
  const value = data.get(name);
  return typeof value === "string" ? value.trim() : "";
}

export function FranchisePayouts({session}: {session: AdminSession}) {
  const client = useQueryClient();
  const query = useQuery({queryKey: ["franchise-payouts", session.selected_country], queryFn: ({signal}) => getFranchisePayouts(signal), refetchInterval: 15_000});
  const [holder, setHolder] = useState("");
  const [selectedPayout, setSelectedPayout] = useState("");
  const [action, setAction] = useState("CANCEL_PAYOUT");
  const [error, setError] = useState("");
  const mutation = useMutation({
    mutationFn: (input: AdminOperationInput) => submitOperation(input, session.csrf_token),
    onSuccess: () => { void client.invalidateQueries({queryKey: ["operations"]}); void client.invalidateQueries({queryKey: ["franchise-payouts"]}); },
  });
  if (query.isPending) return <section className="panel"><h2>Bank payouts</h2><p>Loading verified balances…</p></section>;
  if (query.isError) return <section className="panel"><h2>Bank payouts</h2><p>Payout balances could not be loaded.</p><Button variant="secondary" onClick={() => {void query.refetch();}}>Retry payout balances</Button></section>;
  const view = query.data;
  const eligible = view.accounts.filter(a => a.bank_ready && a.bank_reference && a.available_minor > 0 && a.debt_minor === 0 && !a.requires_reconciliation);
  const account = eligible.find(a => `${a.holder_id}:${a.currency}` === holder);
  const manageable = view.payouts.filter(p => p.can_cancel || p.can_retry);
  const payout = manageable.find(p => p.id === selectedPayout);
  const busy = mutation.isPending || mutation.isSuccess || !session.assurance.fresh_auth;
  const submit = (input: AdminOperationInput) => { if (!busy) mutation.mutate(input); };
  return <section className="panel">
    <h2>Bank payouts</h2>
    <p>Available balances exclude money already paid or reserved. Only verified bank confirmations count as paid.</p>
    {!view.provider_configured ? <p className="empty-copy">Bank transfers are unavailable. Approved earnings remain recorded; new payouts are paused.</p> : null}
    {view.accounts.length === 0 ? <p className="empty-copy">No accrued holder balances yet.</p> : <div className="table-scroll"><table className="reports-table">
      <thead><tr><th>Holder</th><th>Earned</th><th>Bank paid</th><th>Reserved</th><th>Available</th><th>Review</th></tr></thead>
      <tbody>{view.accounts.map(a => <tr key={`${a.holder_id}:${a.currency}`}><td>{a.holder_name ?? a.holder_id}<br/><small>{a.bank_ready ? "Bank verified" : "Bank verification required"}</small></td><td>{money(a.earned_minor, a.currency)}</td><td>{money(a.paid_minor, a.currency)}</td><td>{money(a.reserved_minor, a.currency)}</td><td>{money(a.available_minor, a.currency)}</td><td>{a.debt_minor > 0 ? `Debt ${money(a.debt_minor, a.currency)}` : a.requires_reconciliation ? "Reconciliation required" : "Clear"}</td></tr>)}</tbody>
    </table></div>}
    <form className="franchise-form" aria-label="Request a franchise payout" onSubmit={event => {
      event.preventDefault(); setError("");
      const data = new FormData(event.currentTarget);
      try {
        if (!view.provider_configured || !account?.bank_reference) throw new Error("Choose a holder with an available balance and verified bank account.");
        const amount = moneyToMinor(field(data, "amount"));
        if (amount <= 0 || amount > account.available_minor) throw new Error("Amount must be greater than zero and within the available balance.");
        submit({domain: "FRANCHISE", action: "REQUEST_PAYOUT", target_id: crypto.randomUUID(), reason: field(data, "reason"), payload: {holder_id: account.holder_id, bank_reference: account.bank_reference, amount_minor: amount, currency: account.currency}});
      } catch (caught) {setError(caught instanceof Error ? caught.message : "Check the payout request.");}
    }}>
      <label>Payout holder<select required value={holder} onChange={event => {setHolder(event.target.value); mutation.reset(); setError("");}}><option value="">Choose a verified holder</option>{eligible.map(a => <option key={`${a.holder_id}:${a.currency}`} value={`${a.holder_id}:${a.currency}`}>{a.holder_name ?? a.holder_id} · {money(a.available_minor, a.currency)} available</option>)}</select></label>
      <label>Payout amount<input name="amount" inputMode="decimal" required aria-describedby="payout-currency"/></label>
      <p id="payout-currency">{account ? `Amounts in ${account.currency}. Destination comes from the holder’s verified bank account.` : "Select a holder to see the currency and available balance."}</p>
      <label>Payout approval reason<textarea name="reason" minLength={8} maxLength={500} required/></label>
      <Button type="submit" disabled={busy || !view.provider_configured || !account}>Request payout approval</Button>
    </form>
    {view.payouts.length === 0 ? <p className="empty-copy">No payout requests have been approved.</p> : <div className="table-scroll"><table className="reports-table">
      <thead><tr><th>Payout reference</th><th>Holder</th><th>Amount</th><th>Status</th><th>Bank confirmation</th></tr></thead>
      <tbody>{view.payouts.map(p => <tr key={p.id}><td>{p.id}</td><td>{p.holder_id}</td><td>{money(p.amount_minor, p.currency)}</td><td>{payoutLabels[p.status]}{p.requires_reconciliation ? " · Reconciliation required" : ""}</td><td>{p.settlement_reference ?? "Awaiting verified confirmation"}</td></tr>)}</tbody>
    </table></div>}
    {manageable.length > 0 ? <form className="franchise-form" aria-label="Manage a franchise payout" onSubmit={event => {
      event.preventDefault(); setError("");
      if (!payout || (action === "CANCEL_PAYOUT" ? !payout.can_cancel : !payout.can_retry)) {setError("Refresh and choose an allowed payout operation."); return;}
      const data = new FormData(event.currentTarget);
      submit({domain: "FRANCHISE", action, target_id: payout.id, reason: field(data, "reason"), payload: {payout_id: payout.id, expected_revision: payout.revision}});
    }}>
      <label>Payout to manage<select value={selectedPayout} required onChange={event => {const next = manageable.find(p => p.id === event.target.value); setSelectedPayout(event.target.value); setAction(next?.can_cancel ? "CANCEL_PAYOUT" : "RETRY_PAYOUT"); mutation.reset();}}><option value="">Choose a payout</option>{manageable.map(p => <option key={p.id} value={p.id}>{p.id} · {payoutLabels[p.status]}</option>)}</select></label>
      <label>Payout operation<select value={action} onChange={event => {setAction(event.target.value);}}>{payout?.can_cancel ? <option value="CANCEL_PAYOUT">Cancel before bank submission</option> : null}{payout?.can_retry ? <option value="RETRY_PAYOUT">Resume verified reconciliation</option> : null}</select></label>
      <p>Transfers with an uncertain outcome remain reserved. Reconciliation never changes the destination or assumes a transfer failed.</p>
      <label>Payout change reason<textarea name="reason" minLength={8} maxLength={500} required/></label>
      <Button type="submit" disabled={busy || !payout}>Request payout change approval</Button>
    </form> : null}
    {!session.assurance.fresh_auth ? <a href="/login?reauth=mfa">Refresh MFA to request a payout operation</a> : null}
    {error || mutation.error ? <p role="alert">{error || (mutation.error instanceof Error ? mutation.error.message : "The payout operation could not be submitted.")}</p> : null}
    {mutation.isSuccess ? <p role="status">Submitted for independent approval. A request does not confirm a bank transfer. <a href="/operations">Review pending operations</a>.</p> : null}
  </section>;
}
