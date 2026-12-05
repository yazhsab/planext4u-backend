import {useEffect, useRef, useState, type ReactNode, type SubmitEvent} from "react";
import {useQueryClient} from "@tanstack/react-query";
import {Link, useOutletContext} from "react-router";

import {APIError, submitOperation, type AdminOperationInput, type AdminSession} from "../api/client";
import {
  canPublishVendorBankReplacement, canReadVendorBankReplacement, getVendorBankProposal, isCurrentVendorBankProposal,
  vendorBankProposalID, vendorBankReplacementAction, vendorBankReplacementPayload, type VendorBankProposal,
} from "../api/vendor-bank-replacement";
import {Button} from "../components/button";
import {VendorBankQueue} from "../components/vendor-bank-queue";
import {VendorBankEvidence} from "../components/vendor-bank-review";

type PendingRequest = {input: AdminOperationInput; correlation: string};
type Phase = "idle" | "sending" | "uncertain" | "sent" | "recheck";

export function VendorBankReplacementsPage() {
  const session = useOutletContext<AdminSession>();
  if (!canReadVendorBankReplacement(session)) {
    return <section className="panel management-section"><h1>Vendor bank replacement</h1><p>This review requires India access and permission to read the Partner and Integration hubs.</p></section>;
  }
  const scope = [session.subject_id, session.selected_country, session.assurance.auth_time, session.policy_revision, session.global_policy_revision].join(":");
  return <VendorBankReview key={scope} session={session}/>;
}

function VendorBankReview({session}: {session: AdminSession}) {
  const cache = useQueryClient();
  const active = useRef<AbortController | null>(null);
  const pending = useRef<PendingRequest | null>(null);
  const previewHeading = useRef<HTMLHeadingElement | null>(null);
  const [proposal, setProposal] = useState<VendorBankProposal | null>(null);
  const [loading, setLoading] = useState(false);
  const [phase, setPhase] = useState<Phase>("idle");
  const [message, setMessage] = useState("");
  const fresh = session.assurance.fresh_auth && session.assurance.mfa_satisfied;
  const allowed = canPublishVendorBankReplacement(session);
  const locked = phase === "sending" || phase === "uncertain";
  useEffect(() => () => {active.current?.abort(); active.current = null; pending.current = null;}, []);
  useEffect(() => {if (proposal) previewHeading.current?.focus();}, [proposal]);

  function clear() {
    setProposal(null);
    setMessage("");
    setPhase("idle");
  }

  async function load(id: string) {
    if (active.current || locked) return;
    clear();
    if (!vendorBankProposalID.safeParse(id).success) {
      setMessage("Enter the exact vendor proposal ID.");
      return;
    }
    const controller = new AbortController();
    active.current = controller;
    setLoading(true);
    try {
      const next = await getVendorBankProposal(id, controller.signal);
      if (!controller.signal.aborted) setProposal(next);
    } catch (error) {
      if (!controller.signal.aborted) setMessage(error instanceof APIError && error.status === 403
        ? "This proposal requires managed access to both hubs in India."
        : "The proposal is unavailable in this workspace. Check the exact ID and try again.");
    } finally {
      if (active.current === controller) {active.current = null; setLoading(false);}
    }
  }

  function lookup(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    if (active.current || locked) return;
    const form = event.currentTarget;
    const id = new FormData(form).get("proposal");
    if (typeof id === "string" && vendorBankProposalID.safeParse(id.trim()).success) form.reset();
    void load(typeof id === "string" ? id.trim() : "");
  }

  async function submit(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    if (active.current || !proposal || !allowed || !fresh || phase === "sent" || phase === "recheck" ||
      proposal.vendor_id === session.subject_id || !isCurrentVendorBankProposal(proposal)) return;
    const retry = pending.current !== null;
    let request = pending.current;
    setMessage("");
    if (!request) {
      const form = new FormData(event.currentTarget);
      const input = form.get("reason");
      const reason = typeof input === "string" ? input.trim() : "";
      if (reason.length < 8 || reason.length > 500 || form.get("confirmed") !== "on") {
        setMessage("Add a reason between 8 and 500 characters and confirm the masked destination and revision.");
        return;
      }
      request = {
        input: {domain: "POLICY", action: vendorBankReplacementAction, target_id: proposal.vendor_id, reason,
          payload: {expected_application_revision: proposal.expected_application_revision, proposal_id: proposal.id}},
        correlation: `admin-web-${crypto.randomUUID()}`,
      };
      pending.current = request;
    }
    const controller = new AbortController();
    active.current = controller;
    setPhase("sending");
    try {
      const change = await submitOperation(request.input, session.csrf_token, request.correlation, controller.signal);
      if (controller.signal.aborted) return;
      const {command} = change;
      const terms = vendorBankReplacementPayload.safeParse(command.payload).data;
      if (change.country !== session.selected_country || change.requested_by !== session.subject_id || change.risk !== "HIGH" ||
        command.domain !== request.input.domain || command.action !== request.input.action || command.target_id !== proposal.vendor_id ||
        command.reason !== request.input.reason || command.correlation_id !== request.correlation || terms?.proposal_id !== proposal.id ||
        terms.expected_application_revision !== proposal.expected_application_revision) throw new Error("Unmatched replacement request");
      pending.current = null;
      setPhase("sent");
      setMessage(change.status === "PENDING_APPROVAL" ? "Request submitted. A different authorized administrator must approve it." : "This request already has a decision. Review its status in Operations.");
      void cache.invalidateQueries({queryKey: ["admin", "operations"]});
    } catch (error) {
      if (controller.signal.aborted) return;
      if (!retry && error instanceof APIError && [400, 401, 403, 404, 409, 422].includes(error.status)) {
        pending.current = null;
        setPhase("recheck");
        setMessage("The request was declined. Recheck the proposal and your current authority.");
      } else {
        setPhase("uncertain");
        setMessage("The request outcome could not be confirmed. Review Operations or retry the original request.");
      }
    } finally {
      if (active.current === controller) active.current = null;
    }
  }

  let requestControls: ReactNode = null;
  if (proposal) {
    if (!isCurrentVendorBankProposal(proposal)) requestControls = <p>This proposal is closed or its application revision has changed. Ask the vendor to check the current request.</p>;
    else if (proposal.vendor_id === session.subject_id) requestControls = <p>Another administrator must request a change for your own account.</p>;
    else if (!allowed) requestControls = <p>Publishing permission in both hubs is required to request approval.</p>;
    else if (!fresh) requestControls = <Link to="/login?reauth=mfa">Refresh MFA to request approval</Link>;
    else if (phase === "recheck") requestControls = <Button variant="secondary" onClick={() => {void load(proposal.id);}}>Recheck proposal</Button>;
    else if (phase !== "sent") requestControls = <form className="franchise-form" aria-label="Request vendor bank replacement approval" autoComplete="off" onSubmit={event => {void submit(event);}} noValidate>
      <p>Independent approval can replace the vendor’s payout destination after the service checks current verification and unresolved payouts. Keep bank details out of the reason.</p>
      <label>Approval reason<textarea name="reason" required minLength={8} maxLength={500} autoComplete="off" disabled={locked}/></label>
      <label className="checkbox-label"><input name="confirmed" type="checkbox" required disabled={locked}/>I reviewed the masked destination and application revision.</label>
      <Button type="submit" disabled={phase === "sending"}>{phase === "sending" ? "Submitting…" : phase === "uncertain" ? "Retry original replacement request" : "Request independent approval"}</Button>
    </form>;
  }

  return <div className="page-stack management-workspace">
    <header className="page-header"><div><p className="eyebrow">Partner and Integration hubs</p><h1>Vendor bank replacement</h1>
      <p className="page-intro">Review a vendor’s verified replacement proposal for India and request an independent decision.</p></div></header>
    <VendorBankQueue session={session} busy={locked || loading} onPreview={id => {void load(id);}}/>
    <section className="panel management-section" aria-labelledby="vendor-bank-lookup">
      <h2 id="vendor-bank-lookup">Find a replacement proposal</h2>
      <p>Use the exact proposal ID supplied by the vendor. The review displays bank account endings and application revisions.</p>
      <form className="franchise-form" aria-label="Find a vendor bank proposal" autoComplete="off" onSubmit={lookup} noValidate>
        <label>Proposal ID<input name="proposal" required maxLength={36} autoComplete="off" autoCapitalize="none" spellCheck={false} disabled={locked || loading} onInput={clear}/></label>
        <Button type="submit" disabled={locked || loading}>{loading ? "Checking proposal…" : "Preview proposal"}</Button>
      </form>
      {loading && <p role="status">Checking the scoped proposal…</p>}
      {proposal && <Button variant="secondary" disabled={locked} onClick={clear}>Clear preview</Button>}
    </section>
    {proposal && <section className="panel management-section" aria-labelledby="vendor-bank-proposal">
      <h2 id="vendor-bank-proposal" ref={previewHeading} tabIndex={-1}>Masked proposal review</h2>
      <VendorBankEvidence proposal={proposal}/>
      {requestControls}
    </section>}
    {message && <p role={phase === "sent" ? "status" : "alert"}>{message} {(phase === "sent" || phase === "uncertain") && <Link to="/operations">Review privileged operations</Link>}</p>}
  </div>;
}
