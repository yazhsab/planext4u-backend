import {useState} from "react";
import {useMutation, useQuery, useQueryClient} from "@tanstack/react-query";
import {approveOperation, rejectOperation, type AdminOperationChange, type AdminSession} from "../api/client";
import {
  canPublishVendorBoostRates, getVendorBoostRates, laterBoostInstant, parseVendorBoostRateChange, vendorBoostRateQueryKey,
} from "../api/vendor-boost-rates";
import {Button} from "./button";
import {VendorBoostRateDetails} from "./vendor-boost-rate-terms";

export function VendorBoostRateReview({change, session}: {change: AdminOperationChange; session: AdminSession}) {
  const [open, setOpen] = useState(false);
  const [reason, setReason] = useState("");
  const client = useQueryClient();
  const authority = change.country === session.selected_country && canPublishVendorBoostRates(session);
  const fresh = session.assurance.fresh_auth && session.assurance.mfa_satisfied;
  const terms = authority && fresh ? parseVendorBoostRateChange(change) : undefined;
  const pending = change.status === "PENDING_APPROVAL";
  const independent = change.requested_by !== session.subject_id;
  const scope = terms ? {placement_code: terms.placement_code, duration_seconds: terms.duration_seconds} : undefined;
  const head = useQuery({
    queryKey: vendorBoostRateQueryKey(session, scope),
    queryFn: ({signal}) => getVendorBoostRates(session.selected_country, scope, signal),
    enabled: open && pending && independent && scope !== undefined,
    retry: false,
  });
  const canApprove = terms !== undefined && head.data?.enabled === true && !head.isError && !head.isFetching &&
    (head.data.head?.revision ?? 0) === terms.expected_revision &&
    (!head.data.head || laterBoostInstant(terms.effective_at, head.data.head.effective_at)) &&
    Date.parse(terms.effective_at) > Date.now();
  const decision = useMutation({
    mutationFn: async (approve: boolean) => {
      const result = approve ? await approveOperation(change, session.csrf_token) :
        await rejectOperation(change, reason.trim(), session.csrf_token);
      const recorded = parseVendorBoostRateChange(result);
      if (result.id !== change.id || result.country !== change.country || result.command.target_id !== change.command.target_id ||
          result.requested_by !== change.requested_by || result.approved_by !== session.subject_id ||
          result.revision !== change.revision + 1 || result.status !== (approve ? "EXECUTED" : "REJECTED") ||
          !terms || !recorded || Object.entries(terms).some(([name, value]) => Reflect.get(recorded, name) !== value)) {
        throw new Error("The decision response could not be matched to this request. Refresh the change register.");
      }
      return result;
    },
    onSuccess: async () => {
      await Promise.all([
        client.invalidateQueries({queryKey: ["admin", "operations"]}),
        client.invalidateQueries({queryKey: ["admin", "vendor-boost-rates"]}),
      ]);
    },
  });

  return <details className="approval-actions boost-rate-review" onToggle={event => {setOpen(event.currentTarget.open);}}>
    <summary>{pending ? "Review Boost rate" : "View Boost rate terms"}</summary>
    <div>
      {!authority && <p>Communications publication permission is required to review these terms.</p>}
      {authority && !fresh && <a href="/login?reauth=mfa">Refresh MFA to review these terms</a>}
      {authority && fresh && !terms && <p role="alert">The exact rate terms could not be verified.</p>}
      {scope && terms && <>
        <VendorBoostRateDetails scope={scope} terms={terms} revision={terms.expected_revision + 1} target={change.command.target_id}/>
        <p>Expected previous revision {terms.expected_revision}. {change.command.reason}</p>
        {!pending && change.approved_by && <p>{change.status === "EXECUTED" ? "Approved by" : "Rejected by"} <code>{change.approved_by}</code></p>}
        {pending && !independent && <p>Awaiting another administrator.</p>}
        {pending && independent && <>
          {head.isFetching && <p role="status">Checking the latest approved revision…</p>}
          {head.isError && <p role="alert">The approved revision could not be verified.</p>}
          {head.data?.enabled === false && <p>Boost rate publication is off.</p>}
          {!head.isFetching && !head.isError && head.data?.enabled && !canApprove &&
            <p role="alert">The rate revision or effective time changed. Request updated terms before approving.</p>}
          <Button type="button" disabled={!canApprove || decision.isPending || decision.isSuccess}
            onClick={() => {if (canApprove) decision.mutate(true);}}>Approve Boost rate</Button>
          <label><span>Rejection reason</span><input value={reason} onChange={event => {setReason(event.target.value);}} minLength={8} maxLength={500}/></label>
          <Button type="button" variant="secondary" disabled={reason.trim().length < 8 || reason.trim().length > 500 || decision.isPending || decision.isSuccess}
            onClick={() => {if (reason.trim().length >= 8 && reason.trim().length <= 500) decision.mutate(false);}}>Reject Boost rate</Button>
          {decision.isError && <p role="alert">{decision.error.message}</p>}
        </>}
      </>}
    </div>
  </details>;
}
