import {useEffect, useRef, useState} from "react";
import {useQuery, useQueryClient} from "@tanstack/react-query";
import {Link} from "react-router";

import {APIError, approveOperation, rejectOperation, type AdminOperationChange, type AdminSession} from "../api/client";
import {
  canPublishVendorBankReplacement, canReadVendorBankReplacement, getVendorBankProposal, isCurrentVendorBankProposal,
  vendorBankProposalID, vendorBankReplacementPayload, type VendorBankProposal, type VendorBankReplacementTerms,
} from "../api/vendor-bank-replacement";
import {Button} from "./button";

const statuses = {PENDING_APPROVAL: "Pending approval", CANCELLED: "Cancelled", APPLIED: "Applied"};

export function VendorBankEvidence({proposal}: {proposal: VendorBankProposal}) {
  return <dl className="vendor-bank-evidence">
    <div><dt>Vendor ID</dt><dd><code>{proposal.vendor_id}</code></dd></div>
    <div><dt>Proposal ID</dt><dd><code>{proposal.id}</code></dd></div>
    <div><dt>{proposal.status === "APPLIED" ? "Previous bank account" : "Bank account at submission"}</dt><dd>{proposal.current_last4 ? `Ending in ${proposal.current_last4}` : "Ending unavailable"}</dd></div>
    <div><dt>Proposed bank account</dt><dd>Ending in {proposal.candidate_last4}</dd></div>
    <div><dt>Expected application revision</dt><dd>{proposal.expected_application_revision}</dd></div>
    <div><dt>Current application revision</dt><dd>{proposal.current_application_revision}</dd></div>
    <div><dt>Proposal status</dt><dd>{statuses[proposal.status]}</dd></div>
    {proposal.applied_application_revision !== undefined && <div><dt>Applied application revision</dt><dd>{proposal.applied_application_revision}</dd></div>}
  </dl>;
}

type DecisionProps = {change: AdminOperationChange; session: AdminSession};

export function VendorBankReplacementDecision({change, session}: DecisionProps) {
  const [open, setOpen] = useState(false);
  const terms = vendorBankReplacementPayload.safeParse(change.command.payload).data;
  if (!canReadVendorBankReplacement(session) || change.country !== session.selected_country) return <span className="quiet-status">Review unavailable</span>;
  if (!terms || !vendorBankProposalID.safeParse(change.command.target_id).success || change.risk !== "HIGH") {
    return <span role="alert">The replacement request could not be verified.</span>;
  }
  const scope = [session.subject_id, session.selected_country, session.assurance.auth_time, session.policy_revision, session.global_policy_revision, change.id, change.revision].join(":");
  return <details className="approval-actions" onToggle={event => {setOpen(event.currentTarget.open);}}>
    <summary>Review bank replacement</summary>
    {open && <VendorBankDecisionContent key={scope} change={change} session={session} terms={terms}/>}
  </details>;
}

function VendorBankDecisionContent({change, session, terms}: DecisionProps & {terms: VendorBankReplacementTerms}) {
  const cache = useQueryClient();
  const active = useRef<AbortController | null>(null);
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [changed, setChanged] = useState(false);
  const [error, setError] = useState("");
  const [done, setDone] = useState(false);
  const permitted = canPublishVendorBankReplacement(session) && change.requested_by !== session.subject_id &&
    change.command.target_id !== session.subject_id && change.requested_by !== change.command.target_id;
  const fresh = session.assurance.fresh_auth && session.assurance.mfa_satisfied;
  const query = useQuery({
    queryKey: ["admin", "vendor-bank-review", session.subject_id, session.selected_country, session.assurance.auth_time, session.policy_revision, session.global_policy_revision, change.id, change.revision, terms.proposal_id],
    queryFn: ({signal}) => getVendorBankProposal(terms.proposal_id, signal), retry: false, gcTime: 0,
  });
  useEffect(() => () => {active.current?.abort(); active.current = null;}, []);
  const proposal = query.data && !query.isError && query.data.vendor_id === change.command.target_id &&
    query.data.expected_application_revision === terms.expected_application_revision ? query.data : undefined;
  const canDecide = permitted && fresh && !!proposal && !busy && !query.isFetching && !done;
  const canApprove = canDecide && !changed && isCurrentVendorBankProposal(proposal);

  function refresh() {
    setError("");
    setChanged(false);
    void query.refetch();
  }

  async function decide(approve: boolean) {
    if (active.current || !canDecide || (approve ? !canApprove : reason.trim().length < 8 || reason.trim().length > 500)) return;
    const controller = new AbortController();
    active.current = controller;
    setBusy(true);
    setError("");
    try {
      if (approve) {
        const latest = await getVendorBankProposal(terms.proposal_id, controller.signal);
        if (controller.signal.aborted) return;
        if (latest.vendor_id !== proposal.vendor_id || latest.expected_application_revision !== terms.expected_application_revision ||
          latest.candidate_last4 !== proposal.candidate_last4 || latest.current_last4 !== proposal.current_last4 || !isCurrentVendorBankProposal(latest)) {
          setChanged(true);
          setError("The proposal changed. Refresh the masked review before making a decision.");
          return;
        }
      }
      const result = approve ? await approveOperation(change, session.csrf_token, controller.signal) :
        await rejectOperation(change, reason.trim(), session.csrf_token, controller.signal);
      if (controller.signal.aborted) return;
      if (result.id !== change.id || result.country !== change.country || result.revision !== change.revision + 1 ||
        result.status !== (approve ? "EXECUTED" : "REJECTED") || result.approved_by !== session.subject_id) throw new Error("Unmatched decision");
      setDone(true);
      void cache.invalidateQueries({queryKey: ["admin", "operations"]});
    } catch (cause) {
      if (controller.signal.aborted) return;
      setError(cause instanceof APIError && cause.status >= 400 && cause.status < 500 ? cause.message :
        "The decision could not be confirmed. Refresh Operations to check the current status.");
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false);}
    }
  }

  return <div className="vendor-bank-decision">
    {query.isPending && <p role="status">Checking the current masked proposal…</p>}
    {(query.isError || query.data && !proposal) && <p role="alert">The scoped proposal or its exact application revision could not be verified.</p>}
    {proposal && <><VendorBankEvidence proposal={proposal}/><p>Approval reason: {change.command.reason}</p>
      {!isCurrentVendorBankProposal(proposal) && <p role="alert">The proposal is closed or its current application revision differs. Approval is unavailable.</p>}
      <p>The service checks the verified destination and unresolved payouts before applying an approved change.</p>
    </>}
    {!permitted ? <p>Publication permission in both hubs and an independent administrator are required.</p>
      : !fresh && <Link to="/login?reauth=mfa">Refresh MFA to make a decision</Link>}
    {(changed || query.isError) && <Button type="button" variant="secondary" disabled={busy || query.isFetching} onClick={refresh}>Refresh masked review</Button>}
    <Button type="button" disabled={!canApprove} onClick={() => {void decide(true);}}>Approve replacement</Button>
    <label>Rejection reason<input value={reason} onChange={event => {setReason(event.target.value);}} disabled={!canDecide} minLength={8} maxLength={500} autoComplete="off"/></label>
    <Button type="button" variant="secondary" disabled={!canDecide || reason.trim().length < 8} onClick={() => {void decide(false);}}>Reject request</Button>
    {error && <p role="alert">{error}</p>}
    {done && <p role="status">Decision recorded. Refreshing the change register…</p>}
  </div>;
}
