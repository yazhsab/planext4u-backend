import { zodResolver } from "@hookform/resolvers/zod";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, CheckCircle2, ClipboardCheck, LockKeyhole, Plus, RefreshCw } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { useForm } from "react-hook-form";
import { useOutletContext } from "react-router";
import { z } from "zod";

import {
  advertisingCashAdjustmentAction, advertisingCashAdjustmentEvidence, advertisingCashChangeID,
  advertisingCashOperationEvidence, advertisingCashReceiptAction, advertisingCashReceiptTarget,
  advertisingCashNettingAction,advertisingCashNettingEvidence,
  advertisingZeroCashAction,advertisingZeroCashTarget,advertisingZeroCashEvidence,
  advertisingSplitCreditAction,advertisingSplitCreditTarget,advertisingSplitCreditEvidence,
  advertisingSplitDebitAction,advertisingSplitDebitEvidence,
} from "../api/advertising";
import {geographicAllocationAction,geographicAllocationEvidence} from "../api/advertising-geography";
import {advertisingFeeTaxAction,advertisingFeeTaxOperationEvidence} from "../api/advertising-fee-tax";
import {boundPhotoRecoveryAction, photoRecoveryFields, getPhotoRecoveryStatus, canReadPhotoRecovery, boundDeliveryPhotoErasureAction, parseBoundDeliveryPhotoPayload, deliveryPhotoFields, unusedDeliveryPhotoTombstoneAction, getDeliveryPhotoTombstoneStatus, parseUnusedDeliveryPhotoPayload, boundDeliverySignatureErasureAction, boundSignatureRecoveryAction, canManageErasure, erasureActions, erasureLabels, getAddressErasureStatus, getMediaErasureStatus, getSignatureRecoveryStatus, isErasureSubject, isMediaVersionErasure, notificationPreferenceErasureAction, parseErasurePayload, parseSignatureRecoveryPayload, savedAddressErasureAction, signatureRecoveryFields, type ErasureAction, type MediaErasureAction} from "../api/data-erasure";
import {canReadVendorBankReplacement, isVendorBankReplacement} from "../api/vendor-bank-replacement";
import {canReadVendorBoostRates, isVendorBoostRateChange} from "../api/vendor-boost-rates";
import {
  APIError,
  approveOperation,
  type AdminOperationChange,
  type AdminOperationInput,
  type AdminSession,
  listOperations,
  rejectOperation,
  submitOperation,
} from "../api/client";
import { broadcastDraft, cancelBroadcastAction, scheduleBroadcastAction, validBroadcastCopy } from "../api/segmented-push";
import { orderEmailPublicationTerms, publishOrderEmailAction } from "../api/order-email-templates";
import { OrderEmailPreview } from "../components/order-email-preview";
import { Badge } from "../components/badge";
import { Button } from "../components/button";
import { StatePanel } from "../components/state-panel";
import { allows } from "../components/governed-form";
import { VendorBankReplacementDecision } from "../components/vendor-bank-review";
import {VendorBoostRateReview} from "../components/vendor-boost-rate-review";
import {indiaDateTime} from "../india";

const domainSchema = z.enum(["CATALOG", "ORDER", "PAYMENT", "WALLET", "CAMPAIGN", "CMS", "SUPPORT", "REPORTING", "SUPPLY", "RESTAURANT", "DISPATCH", "SETTLEMENT", "FRANCHISE", "CONTENT", "POLICY", "COUNTRY", "EMERGENCY", "INTELLIGENCE"]);
const operationSchema = z.object({
  domain: domainSchema,
  action: z.string().min(1),
  targetID: z.string().trim().min(1, "Enter the target identifier.").max(128).regex(/^[A-Za-z0-9._:-]+$/, "Use letters, numbers, dots, colons, underscores, or hyphens."),
  reason: z.string().trim().min(8, "Explain the verified reason in at least 8 characters.").max(500),
  payload: z.string().refine((value) => parsePayload(value) !== null, "Enter a JSON object without password, token, or secret fields."),
});
type OperationValues = z.infer<typeof operationSchema>;
type OperationDomain = OperationValues["domain"];

const domainCapabilities: Record<OperationDomain, string> = {
  CATALOG: "admin.catalog.manage",
  ORDER: "admin.order.manage",
  PAYMENT: "admin.payment.manage",
  WALLET: "admin.wallet.manage",
  CAMPAIGN: "admin.campaign.manage",
  CMS: "admin.config.manage",
  SUPPORT: "admin.support.manage",
  REPORTING: "admin.reporting.export",
  SUPPLY: "admin.supply.manage",
  RESTAURANT: "admin.restaurant.manage",
  DISPATCH: "admin.dispatch.manage",
  SETTLEMENT: "admin.settlement.manage",
  FRANCHISE: "admin.franchise.manage",
  CONTENT: "admin.content.manage",
  POLICY: "admin.policy.manage",
  COUNTRY: "admin.country.manage",
  EMERGENCY: "admin.emergency.manage",
  INTELLIGENCE: "admin.intelligence.manage",
};

const actionOptions: Record<OperationDomain, {value: string; label: string}[]> = {
  CATALOG: [{value: "UPSERT", label: "Save catalogue change"}, {value: "PUBLISH", label: "Publish"}, {value: "UNPUBLISH", label: "Unpublish"}, {value: "APPROVE", label: "Approve listing"}, {value: "REJECT", label: "Reject listing"}],
  ORDER: [{value: "CANCEL", label: "Cancel order"}, {value: "STATUS_OVERRIDE", label: "Override status"}, {value: "REFUND_APPROVE", label: "Approve refund"}],
  PAYMENT: [{value: "REFUND", label: "Issue refund"}, {value: "RECONCILE", label: "Reconcile payment"}, {value: "MARK_COD_COLLECTED", label: "Mark COD collected"}],
  WALLET: [{value: "ADJUST", label: "Adjust points"}, {value: "REVERSE", label: "Reverse entry"}, {value: "FREEZE", label: "Freeze wallet"}],
  CAMPAIGN: [{value: "UPSERT", label: "Save campaign"}, {value: "ACTIVATE", label: "Activate campaign"}, {value: "PAUSE", label: "Pause campaign"}],
  CMS: [{value: "UPSERT", label: "Save content revision"}, {value: "PUBLISH", label: "Publish content"}, {value: "ROLLBACK", label: "Roll back content"}],
  SUPPORT: [{value: "UPDATE_CASE", label: "Update case"}, {value: "ESCALATE", label: "Escalate case"}, {value: "RESOLVE", label: "Resolve case"}],
  REPORTING: [{value: "EXPORT", label: "Request export"}],
  SUPPLY: [{value: "APPROVE_VENDOR", label: "Approve vendor"}, {value: "REJECT_VENDOR", label: "Reject vendor"}, {value: "VERIFY_FIELD_VISIT", label: "Verify field visit"}],
  RESTAURANT: [{value: "APPROVE_RESTAURANT", label: "Approve restaurant"}, {value: "SUSPEND_RESTAURANT", label: "Suspend restaurant"}, {value: "ORDER_OVERRIDE", label: "Override restaurant order"}],
  DISPATCH: [{value: "OFFER_TASK", label: "Offer task"}, {value: "REASSIGN_TASK", label: "Reassign task"}, {value: "SUSPEND_RIDER", label: "Suspend rider"}],
  SETTLEMENT: [{value: "APPROVE_PAYOUT", label: "Approve payout"}, {value: "RECONCILE", label: "Reconcile ledger"}, {value: "RETRY_PAYOUT", label: "Retry payout"}],
  FRANCHISE: [{value: "ASSIGN_TERRITORY", label: "Assign territory"}, {value: "UPDATE_SLA", label: "Update SLA"}, {value: "CHECKIN_OVERRIDE", label: "Override check-in"}],
  CONTENT: [{value: "MODERATE", label: "Moderate content"}, {value: "RESTORE", label: "Restore content"}],
  POLICY: [{value: "UPSERT", label: "Save policy revision"}, {value: "PUBLISH", label: "Publish policy"}],
  COUNTRY: [{value: "UPDATE", label: "Update country configuration"}],
  EMERGENCY: [{value: "ESCALATE", label: "Escalate request"}, {value: "SLA_OVERRIDE", label: "Override SLA policy"}],
  INTELLIGENCE: [{value: "PUBLISH", label: "Publish insight"}, {value: "DISMISS", label: "Dismiss insight"}],
};

export function OperationsPage() {
  const session = useOutletContext<AdminSession>();
  const queryClient = useQueryClient();
  const availableDomains = useMemo(() => domainSchema.options.filter((domain) => session.capabilities.includes(domainCapabilities[domain])), [session.capabilities]);
  const query = useQuery({
    queryKey: ["admin", "operations", session.selected_country, session.subject_id, session.assurance.auth_time, session.policy_revision, session.global_policy_revision],
    queryFn: ({signal}) => listOperations(signal),
    enabled: session.capabilities.includes("admin.operations.read"),
    retry: (attempt, error) => !(error instanceof APIError && error.status < 500) && attempt < 2,
    gcTime: 0,
  });

  if (!session.capabilities.includes("admin.operations.read")) {
    return <StatePanel icon={LockKeyhole} title="Operations access unavailable" message="Your administrator role cannot view privileged operations." />;
  }
  if (availableDomains.length === 0) {
    return <StatePanel icon={LockKeyhole} title="No operational domain assigned" message="Your role does not currently include an assigned operational capability." />;
  }
  const changes = query.isError ? undefined : query.data?.changes.filter(change => {
    if (isVendorBankReplacement(change)) return canReadVendorBankReplacement(session) && change.country === session.selected_country;
    if (isVendorBoostRateChange(change)) return canReadVendorBoostRates(session) && change.country === session.selected_country;
    return true;
  });

  return (
    <div className="page-stack">
      <header className="page-header">
        <div><p className="eyebrow">Controlled change</p><h1>Privileged operations</h1></div>
        <Badge tone={session.assurance.fresh_auth ? "success" : "warning"}>{session.assurance.fresh_auth ? "Fresh MFA" : "Re-authentication required"}</Badge>
      </header>
      <p className="page-intro">Submit country-scoped administrative changes. High-risk actions remain pending until a different authorized administrator approves them.</p>

      <OperationForm session={session} domains={availableDomains} onCreated={() => queryClient.invalidateQueries({queryKey: ["admin", "operations"]})} />

      <section className="table-section" aria-labelledby="operations-heading">
        <div className="section-heading">
          <div><h2 id="operations-heading">Change register</h2><p>Selected country: {session.selected_country}</p></div>
          <Button variant="quiet" disabled={query.isFetching} onClick={() => { void query.refetch(); }}><RefreshCw aria-hidden="true" size={16} />Refresh</Button>
        </div>
        {query.isPending ? <div className="table-skeleton" role="status" aria-label="Loading privileged operations">{Array.from({length: 4}, (_, index) => <span key={index} />)}</div> : null}
        {query.isError ? <StatePanel icon={AlertTriangle} tone="danger" title="Operations could not be loaded" message={operationErrorMessage(query.error)} actionLabel="Try again" onAction={() => { void query.refetch(); }} /> : null}
        {changes?.length === 0 ? <StatePanel icon={ClipboardCheck} title="No changes in this country" message="Submitted operations will appear here without exposing other roles or countries." /> : null}
        {changes && changes.length > 0 ? <OperationsTable changes={changes} session={session} /> : null}
      </section>
    </div>
  );
}

function OperationForm({session, domains, onCreated}: {session: AdminSession; domains: OperationDomain[]; onCreated: () => Promise<unknown>}) {
  const initialDomain = domains[0] ?? "CATALOG";
  const {register, handleSubmit, watch, setValue, reset, formState: {errors}} = useForm<OperationValues>({
    resolver: zodResolver(operationSchema),
    defaultValues: {domain: initialDomain, action: actionOptions[initialDomain][0]?.value ?? "", targetID: "", reason: "", payload: "{}"},
  });
  const selectedDomain = watch("domain");
  const mutation = useMutation({
    mutationFn: (input: AdminOperationInput) => submitOperation(input, session.csrf_token),
    onSuccess: async () => {
      reset({domain: selectedDomain, action: actionOptions[selectedDomain][0]?.value ?? "", targetID: "", reason: "", payload: "{}"});
      await onCreated();
    },
  });

  useEffect(() => {
    setValue("action", actionOptions[selectedDomain][0]?.value ?? "");
  }, [selectedDomain, setValue]);

  const submit = handleSubmit((values) => {
    const payload = parsePayload(values.payload);
    if (payload === null || !actionOptions[values.domain].some(action => action.value === values.action)) return;
    mutation.mutate({domain: values.domain, action: values.action, target_id: values.targetID, reason: values.reason, payload});
  });

  return (
    <section className="operation-form-section" aria-labelledby="new-operation-heading">
      <div className="operation-form-intro"><span className="detail-icon"><Plus aria-hidden="true" /></span><div><h2 id="new-operation-heading">New controlled change</h2><p>Payload values are validated by the owning service. Credentials and secrets are rejected.</p></div></div>
      <form className="operation-form" onSubmit={(event) => { void submit(event); }} noValidate>
        <Field label="Domain" error={errors.domain?.message}><select {...register("domain")}>{domains.map((domain) => <option key={domain} value={domain}>{readable(domain)}</option>)}</select></Field>
        <Field label="Action" error={errors.action?.message}><select {...register("action")}>{actionOptions[selectedDomain].map((action) => <option key={action.value} value={action.value}>{action.label}</option>)}</select></Field>
        <Field label="Target identifier" error={errors.targetID?.message}><input {...register("targetID")} autoComplete="off" placeholder="order-001" /></Field>
        <Field label="Verified reason" error={errors.reason?.message} wide><textarea {...register("reason")} rows={3} placeholder="Explain why this change is required and what was verified." /></Field>
        <Field label="Operation payload (JSON object)" error={errors.payload?.message} wide><textarea {...register("payload")} className="code-input" rows={4} spellCheck={false} /></Field>
        <div className="operation-submit">
          <Button type="submit" disabled={mutation.isPending || !session.assurance.fresh_auth}>{mutation.isPending ? "Submitting…" : "Submit controlled change"}</Button>
          {!session.assurance.fresh_auth ? <a href="/login?reauth=mfa">Re-authenticate before submitting</a> : null}
          {mutation.isError ? <p role="alert">{operationErrorMessage(mutation.error)}</p> : null}
          {mutation.isSuccess ? <p role="status"><CheckCircle2 aria-hidden="true" size={16} />Change {mutation.data.status === "PENDING_APPROVAL" ? "submitted for independent approval" : "executed"}.</p> : null}
        </div>
      </form>
    </section>
  );
}

function Field({label, error, wide = false, children}: {label: string; error?: string; wide?: boolean; children: React.ReactNode}) {
  const id = label.toLowerCase().replaceAll(/[^a-z0-9]+/g, "-");
  return <label className={wide ? "operation-field operation-field-wide" : "operation-field"}><span>{label}</span>{children}{error ? <small id={`${id}-error`} role="alert">{error}</small> : null}</label>;
}

function OperationsTable({changes, session}: {changes: AdminOperationChange[]; session: AdminSession}) {
  return (
    <div className="table-scroll" tabIndex={0} aria-label="Scrollable privileged operations table">
      <table className="operations-table">
        <thead><tr><th scope="col">Operation</th><th scope="col">Target</th><th scope="col">Risk</th><th scope="col">Status</th><th scope="col">Requested by</th><th scope="col">Updated</th><th scope="col">Approval</th></tr></thead>
        <tbody>{changes.map((change) => {
          const action = erasureAction(change);
          return <tr key={change.id}>
          <td data-label="Operation"><span className="primary-cell">{readable(change.command.domain)}</span><br />{operationLabel(change)}</td>
          <td data-label="Target">{action && !canManageErasure(session, action) ? "Restricted account" : <code>{change.command.target_id}</code>}</td>
          <td data-label="Risk"><Badge tone={change.risk === "HIGH" ? "warning" : "neutral"}>{readable(change.risk)}</Badge></td>
          <td data-label="Status"><OperationStatus change={change} session={session} action={action}/></td>
          <td data-label="Requested by"><code>{change.requested_by}</code></td>
          <td data-label="Updated"><time dateTime={change.updated_at}>{indiaDateTime.format(new Date(change.updated_at))}</time></td>
          <td data-label="Approval">{isVendorBoostRateChange(change) ? <VendorBoostRateReview change={change} session={session}/> :
            change.status === "PENDING_APPROVAL" ? <PendingActions change={change} session={session} /> :
            <span className="quiet-status">{change.approved_by ? `By ${change.approved_by}` : "No action required"}</span>}</td>
        </tr>;
        })}</tbody>
      </table>
    </div>
  );
}

function OperationStatus({change, session, action}: {change: AdminOperationChange; session: AdminSession; action?: ErasureAction}) {
  if (change.status === "EXECUTED" && action === boundPhotoRecoveryAction && canReadPhotoRecovery(session)) return <PhotoRecoveryReservation change={change} session={session}/>;
  if (change.status === "EXECUTED" && action === unusedDeliveryPhotoTombstoneAction && canManageErasure(session, action)) return <DeliveryPhotoReservation change={change} session={session}/>;
  if (change.status === "EXECUTED" && isMediaVersionErasure(action)) return <MediaErasureProgress change={change} session={session} action={action}/>;
  if (change.status === "EXECUTED" && action === savedAddressErasureAction && canManageErasure(session, action)) {
    return <AddressErasureReceipt change={change} session={session}/>;
  }
  if (change.status === "EXECUTED" && action === boundSignatureRecoveryAction && canManageErasure(session, action)) {
    return <SignatureRecoveryReservation change={change} session={session}/>;
  }
  return <Badge tone={change.status === "EXECUTED" ? "success" : change.status === "REJECTED" ? "danger" : "warning"}>{readable(change.status)}</Badge>;
}

function DeliveryPhotoReservation({change, session}: {change: AdminOperationChange; session: AdminSession}) {
  const [open, setOpen] = useState(false);
  const query = useQuery({
    queryKey: ["admin", "delivery-photo-reservation", session.subject_id, session.selected_country, change.id],
    queryFn: ({signal}) => getDeliveryPhotoTombstoneStatus(change.id, signal),
    enabled: open, retry: false,
  });
  return <details onToggle={event => {setOpen(event.currentTarget.open);}}>
    <summary>Approved · Storage proof required</summary>
    {open && query.isPending && <p role="status">Checking the photo reservation…</p>}
    {open && query.isError && <p role="alert">Photo reservation unavailable.</p>}
    {open && query.data && <p role="status">New media links disabled for the unused photo. Original and derived storage deletion remains unverified.</p>}
  </details>;
}

function AddressErasureReceipt({change, session}: {change: AdminOperationChange; session: AdminSession}) {
  const [open, setOpen] = useState(false);
  const query = useQuery({
    queryKey: ["admin", "address-erasure-receipt", session.subject_id, session.selected_country, change.id],
    queryFn: ({signal}) => getAddressErasureStatus(change.id, signal),
    enabled: open,
    retry: false,
  });
  return <details onToggle={event => {setOpen(event.currentTarget.open);}}>
    <summary>Executed · Erasure receipt</summary>
    {open && query.isPending && <p role="status">Checking the erasure receipt…</p>}
    {open && query.isError && <p role="alert">Erasure receipt unavailable.</p>}
    {open && query.data && <p role="status">{query.data.status === "ERASED_RETAINING_HISTORY"
      ? "Eligible saved-address copies erased. Required purchase evidence retained."
      : "Eligible saved-address copies erased."}</p>}
  </details>;
}

function SignatureRecoveryReservation({change, session}: {change: AdminOperationChange; session: AdminSession}) {
  const [open, setOpen] = useState(false);
  const query = useQuery({
    queryKey: ["admin", "signature-recovery-reservation", session.subject_id, session.selected_country, change.id],
    queryFn: ({signal}) => getSignatureRecoveryStatus(change.id, signal),
    enabled: open,
    retry: false,
  });
  return <details onToggle={event => {setOpen(event.currentTarget.open);}}>
    <summary>Approved · Recovery reservation</summary>
    {open && query.isPending && <p role="status">Checking the recovery reservation…</p>}
    {open && query.isError && <p role="alert">Recovery reservation unavailable.</p>}
    {open && query.data && <p role="status">Approval prepared. Check recovery and restore verification separately.</p>}
  </details>;
}

function PhotoRecoveryReservation({change, session}: {change: AdminOperationChange; session: AdminSession}) {
  const [open, setOpen] = useState(false);
  const query = useQuery({
    queryKey: ["admin", "photo-recovery-reservation", session.subject_id, session.selected_country, change.id],
    queryFn: ({signal}) => getPhotoRecoveryStatus(change.id, signal),
    enabled: open, retry: false,
  });
  const labels = {
    PREPARED: "Approval prepared. Check execution and restore reconciliation separately.",
    RUNNING: "Recovery claimed. Completion and serving require separate verification.",
    BLOCKED: "Recovery unavailable for this approval. Check the current restore incident and reconciliation status.",
  };
  return <details onToggle={event => {setOpen(event.currentTarget.open);}}>
    <summary>Approved · Photo recovery reservation</summary>
    {open && query.isPending && <p role="status">Checking the photo recovery reservation…</p>}
    {open && query.isError && <p role="alert">Photo recovery reservation unavailable.</p>}
    {open && query.data && <p role="status">{labels[query.data.status]}</p>}
  </details>;
}

function MediaErasureProgress({change, session, action}: {change: AdminOperationChange; session: AdminSession; action: MediaErasureAction}) {
  const [open, setOpen] = useState(false);
  const query = useQuery({
    queryKey: ["admin", "media-erasure-status", session.subject_id, session.selected_country, action, change.id],
    queryFn: ({signal}) => getMediaErasureStatus(change.id, signal, action),
    enabled: open,
    retry: false,
    refetchInterval: query => query.state.data?.status === "VERIFIED" ? false : 5_000,
  });
  const statusLabels = {QUEUED: "Queued", RUNNING: "Checking or deleting versions", RETRY: "Waiting to retry", BLOCKED: "Blocked by retention or authority", VERIFIED: "Eligible versions verified deleted"};
  return <details onToggle={event => {setOpen(event.currentTarget.open);}}>
    <summary>Approved · Job status</summary>
    {query.isPending && <p role="status">Checking job status…</p>}
    {query.isError && <p role="alert">Job status unavailable.</p>}
    {query.data && <p role="status">{statusLabels[query.data.status]}</p>}
  </details>;
}

function PendingActions({change, session}: {change: AdminOperationChange; session: AdminSession}) {
  const queryClient = useQueryClient();
  const [reason, setReason] = useState("");
  const approve = useMutation({mutationFn: () => approveOperation(change, session.csrf_token), onSuccess: () => queryClient.invalidateQueries({queryKey: ["admin", "operations"]})});
  const reject = useMutation({mutationFn: () => rejectOperation(change, reason, session.csrf_token), onSuccess: () => queryClient.invalidateQueries({queryKey: ["admin", "operations"]})});
  if (change.requested_by === session.subject_id) return <span className="quiet-status">Awaiting another administrator</span>;
  if (isVendorBankReplacement(change)) return <VendorBankReplacementDecision change={change} session={session}/>;
  const vendorReview = change.command.domain === "CAMPAIGN" &&
    ["APPROVE_VENDOR_PROMOTION_REVIEW", "REJECT_VENDOR_PROMOTION_REVIEW"].includes(change.command.action);
  const cashAction = advertisingCashAction(change);
  const cashAuthority = session.capabilities.includes("admin.policy.manage") && allows(session, "PROGRAM_SETUP", "PUBLISH");
  const freshCashAuthority = cashAuthority && session.assurance.fresh_auth && session.assurance.mfa_satisfied;
  const receiptEvidence = cashAction === advertisingCashReceiptAction && change.command.target_id === advertisingCashReceiptTarget
    ? advertisingCashOperationEvidence.safeParse(change.command.payload).data : undefined;
  const adjustmentEvidence = cashAction === advertisingCashAdjustmentAction && advertisingCashChangeID.safeParse(change.command.target_id).success
    ? advertisingCashAdjustmentEvidence.safeParse(change.command.payload).data : undefined;
  const nettingEvidence = cashAction === advertisingCashNettingAction && change.command.target_id === advertisingCashReceiptTarget
    ? advertisingCashNettingEvidence.safeParse(change.command.payload).data : undefined;
  const geographicEvidence=cashAction===geographicAllocationAction&&advertisingCashChangeID.safeParse(change.command.target_id).success?geographicAllocationEvidence.safeParse(change.command.payload).data:undefined;
  const zeroEvidence=cashAction===advertisingZeroCashAction&&change.command.target_id===advertisingZeroCashTarget?advertisingZeroCashEvidence.safeParse(change.command.payload).data:undefined;
  const splitEvidence=cashAction===advertisingSplitCreditAction&&change.command.target_id===advertisingSplitCreditTarget?advertisingSplitCreditEvidence.safeParse(change.command.payload).data:undefined;
  const splitDebitEvidence=cashAction===advertisingSplitDebitAction&&advertisingCashChangeID.safeParse(change.command.target_id).success?advertisingSplitDebitEvidence.safeParse(change.command.payload).data:undefined;
  const feeTaxEvidence=cashAction===advertisingFeeTaxAction&&change.country==="IN"&&advertisingCashChangeID.safeParse(change.command.target_id).success?advertisingFeeTaxOperationEvidence.safeParse(change.command.payload).data:undefined;
  const cashEvidence = feeTaxEvidence ?? splitDebitEvidence ?? splitEvidence ?? receiptEvidence ?? adjustmentEvidence ?? geographicEvidence ?? nettingEvidence ?? zeroEvidence;
  const broadcastAction = change.command.domain === "SUPPORT" &&
    [scheduleBroadcastAction, cancelBroadcastAction].includes(change.command.action);
  const broadcastTerms = change.command.action === scheduleBroadcastAction
    ? broadcastDraft.safeParse(change.command.payload).data : undefined;
  const validBroadcast = change.command.action === cancelBroadcastAction ||
    (broadcastTerms !== undefined && validBroadcastCopy(broadcastTerms.subject, broadcastTerms.body));
  const orderEmail = change.command.domain === "SUPPORT" && change.command.action === publishOrderEmailAction;
  const emailTerms = orderEmail ? orderEmailPublicationTerms(change) : undefined;
  const emailAuthority = change.country === session.selected_country && session.assurance.mfa_satisfied &&
    session.capabilities.includes("admin.support.manage") && allows(session, "COMMUNICATIONS", "PUBLISH");
  const canDecide = ((!orderEmail && !broadcastAction) || emailAuthority) && session.assurance.fresh_auth && (!cashAction || (freshCashAuthority && change.country === session.selected_country)) && (cashAction!==advertisingFeeTaxAction||session.selected_country==="IN");
  const erasure = erasureAction(change);
  const globalErasure = erasure === notificationPreferenceErasureAction;
  const recovery = erasure === boundSignatureRecoveryAction || erasure === boundPhotoRecoveryAction;
  const recoveryFields = erasure === boundPhotoRecoveryAction ? photoRecoveryFields : signatureRecoveryFields;
  const boundPhoto = erasure === boundDeliveryPhotoErasureAction;
  const photo = erasure === unusedDeliveryPhotoTombstoneAction || boundPhoto;
  const boundSignature = erasure === boundDeliverySignatureErasureAction || recovery;
  const erasureAuthority = erasure ? canManageErasure(session, erasure) : false;
  const parsed = erasure && erasureAuthority ? parseErasurePayload(erasure, change.command.payload) : undefined;
  const erasureTerms = parsed && (globalErasure || parsed.jurisdiction === session.selected_country) &&
    (!(boundSignature || photo) || change.country === session.selected_country && isErasureSubject(erasure, change.command.target_id)) ? parsed : undefined;
  const photoTerms = photo && erasureTerms ? (boundPhoto ? parseBoundDeliveryPhotoPayload(change.command.payload) : parseUnusedDeliveryPhotoPayload(change.command.payload)) : undefined;
  const recoveryTerms = recovery && erasureTerms ? parseSignatureRecoveryPayload(change.command.payload) : undefined;
  const deciding = approve.isPending || reject.isPending;
  return <details className="approval-actions"><summary>Review</summary><div>
    {orderEmail && emailTerms ? <section>
      <h3>Order confirmation email</h3>
      <p>Expected approved version {emailTerms.expected_active_version}. {change.command.reason}</p>
      <OrderEmailPreview subject={emailTerms.subject} body={emailTerms.body} />
    </section> : null}
    {orderEmail && !emailTerms ? <p role="alert">The exact template could not be verified.</p> : null}
    {broadcastAction && validBroadcast ? <section className="order-email-preview">
      <strong>{broadcastTerms ? broadcastTerms.subject : "Cancel this broadcast"}</strong>
      {broadcastTerms && <>
        <p>{broadcastTerms.body}</p>
        <p>Audience {broadcastTerms.audience_id} · revision {broadcastTerms.audience_revision} · generation {broadcastTerms.membership_revision}</p>
        <p>{broadcastTerms.scheduled_at ? indiaDateTime.format(new Date(broadcastTerms.scheduled_at)) : "Send after approval"}</p>
      </>}
      <p>{change.command.reason}</p>
    </section> : null}
    {broadcastAction && !validBroadcast ? <p role="alert">The exact broadcast could not be verified.</p> : null}
    {(orderEmail || broadcastAction) && !emailAuthority ? <p>Communications publication permission and MFA are required to decide this request.</p> : null}
    {vendorReview && <div>
      <strong>{change.command.action === "APPROVE_VENDOR_PROMOTION_REVIEW" ? "Approve for planning" : "Reject proposal"}</strong>
      <p>Proposal revision {String(change.command.payload.expected_revision)}. {change.command.reason}</p>
      {typeof change.command.payload.reason_code === "string" && <p>{readable(change.command.payload.reason_code)}</p>}
    </div>}
    {cashAction && !freshCashAuthority && <p>{cashAuthority ? "Refresh MFA to review the evidence references." : "Program publication permission is required to review this evidence."}</p>}
    {cashAction && freshCashAuthority && !cashEvidence && <p role="alert">The evidence references could not be verified.</p>}
    {canDecide && receiptEvidence && <div className="advertising-cash-evidence">
      <strong>Reconcile advertising cash receipt</strong>
      <p>Provider remittance reference <code>{receiptEvidence.remittance_reference}</code></p>
      <p>Bank movement reference <code>{receiptEvidence.bank_movement_reference}</code></p>
      <p>Approval reason {change.command.reason}</p>
    </div>}
    {canDecide && adjustmentEvidence && <div className="advertising-cash-evidence">
      <strong>Reconcile advertising cash debit adjustment</strong>
      <p>Original receipt <code>{change.command.target_id}</code></p>
      <p>Publisher adjustment reference <code>{adjustmentEvidence.publisher_adjustment_reference}</code></p>
      <p>Bank debit reference <code>{adjustmentEvidence.bank_debit_reference}</code></p>
      <p>Approval reason {change.command.reason}</p>
      <p>Approval rechecks the publisher adjustment and bank debit before recording it against the original receipt.</p>
    </div>}
    {canDecide&&nettingEvidence&&<div className="advertising-cash-evidence">
      <strong>Reconcile advertising netted deposit</strong>
      <p>Netted publisher remittance reference <code>{nettingEvidence.remittance_reference}</code></p>
      <p>Settled bank credit reference <code>{nettingEvidence.bank_movement_reference}</code></p>
      <p>Approval reason {change.command.reason}</p>
      <p>Approval verifies gross earnings, the exact earlier corrections and actual incoming cash. No separate bank debit is recorded.</p>
    </div>}
    {canDecide&&splitEvidence&&<div className="advertising-cash-evidence"><strong>Reconcile a split-credit advertising settlement</strong>
      <p>Publisher remittance reference <code>{splitEvidence.publisher_remittance_reference}</code></p>
      <p>Complete bank-credit confirmation <code>{splitEvidence.account_confirmation_reference}</code></p>
      <p>Approval reason {change.command.reason}</p>
      <p>Approval verifies every issued transfer, actual bank credit and prior correction. The confirmation identifies the complete credit set.</p>
    </div>}
    {canDecide&&splitDebitEvidence&&<div className="advertising-cash-evidence"><strong>Record a physical split-credit debit</strong>
      <p>Original split settlement <code>{change.command.target_id}</code></p>
      <p>Publisher adjustment reference <code>{splitDebitEvidence.publisher_adjustment_reference}</code></p>
      <p>Bank debit reference <code>{splitDebitEvidence.bank_debit_reference}</code></p>
      <p>Approval reason {change.command.reason}</p>
      <p>Approval verifies the settled debit against one actual original bank credit and rechecks both credit capacity and remaining accounting earnings.</p>
    </div>}
    {canDecide&&zeroEvidence&&<div className="advertising-cash-evidence"><strong>Reconcile a no-transfer advertising settlement</strong>
      <p>Publisher settlement reference <code>{zeroEvidence.publisher_settlement_reference}</code></p>
      <p>Independent no-transfer confirmation <code>{zeroEvidence.account_confirmation_reference}</code></p>
      <p>Approval reason {change.command.reason}</p>
      <p>Approval verifies the complete recovery of prior corrections and an independent final confirmation that no bank transfer is required.</p>
    </div>}
    {canDecide&&geographicEvidence&&<div className="advertising-cash-evidence">
      <strong>Approve verified geographic revenue</strong>
      <p>Original cash receipt <code>{change.command.target_id}</code></p>
      <p>Geographic evidence reference <code>{geographicEvidence.allocation_reference}</code></p>
      <p>Reviewed allocation revision {geographicEvidence.expected_revision}</p>
      <p>Approval reason {change.command.reason}</p>
      <p>The service rechecks the independent postal allocation against the original credit and every settled debit before recording franchise revenue.</p>
    </div>}
    {canDecide&&feeTaxEvidence&&<div className="advertising-cash-evidence"><strong>Approve source fee and tax statement</strong>
      <p>Original settlement <code>{change.command.target_id}</code></p><p>Statement reference <code>{feeTaxEvidence.statement_reference}</code></p><p>Independent accounting confirmation <code>{feeTaxEvidence.account_confirmation_reference}</code></p>
      <p>Reviewed fee/tax revision {feeTaxEvidence.expected_revision}</p><p>Approval reason {change.command.reason}</p>
      <p>Approval verifies the complete source charges and policy. Original bank cash is preserved. A new revision requires fresh geographic evidence and franchise cost review.</p>
    </div>}
    {erasure && !erasureAuthority && <p>{globalErasure ? "Global publication" : "Country publication"} authority and fresh MFA are required to review this request.</p>}
    {erasureAuthority && !erasureTerms && <p role="alert">The erasure policy terms could not be verified.</p>}
    {erasure && erasureTerms && <div>
      <strong>{globalErasure ? "Saved notification preferences only" : erasureLabels[erasure]}</strong>
      <p>Account <code>{change.command.target_id}</code> · {globalErasure ? "Global" : erasureTerms.jurisdiction} policy revision {erasureTerms.expected_revision}</p>
      {(boundSignature || boundPhoto) && "namespace_id" in erasureTerms && typeof erasureTerms.namespace_id === "string" &&
        "descriptor_sha256" in erasureTerms && typeof erasureTerms.descriptor_sha256 === "string" && <div className="bound-signature-evidence">
        <p>Storage generation ID <code>{erasureTerms.namespace_id}</code></p>
        <p>Storage descriptor SHA-256 <code>{erasureTerms.descriptor_sha256}</code></p>
        {recoveryTerms && <>
          <p>Policy evidence ID <code>{recoveryTerms.evidence_id}</code></p>
          {recoveryFields.map(([key, label]) => <p key={key}>{label} <code>{recoveryTerms[key]}</code></p>)}
        </>}
      </div>}
      {photoTerms && <div>
        <p>Policy evidence ID <code>{photoTerms.evidence_id}</code></p>
        {"reservation_change_id" in photoTerms && <p>Existing photo reservation ID <code>{photoTerms.reservation_change_id}</code></p>}
        {deliveryPhotoFields.map(([key,label]) => <p key={key}>{label} <code>{photoTerms[key]}</code></p>)}
        <p>Reviewed unused photo revision {photoTerms.expected_asset_revision}</p>
      </div>}
      <p>{change.command.reason}</p>
      <p>{boundPhoto ? "Approval queues deletion of both the original and processed storage versions for this reserved unused photo. Current authority, retention, holds and delivery evidence are rechecked. Job status confirms verified completion." : photo ? "Approval disables new media links for this one unused photo. Original and derived storage deletion still requires separate proof; required delivery evidence is retained." : recovery ? "Approval prepares recovery for this exact asset. The scope stays quarantined until the worker and restore checks complete." :
        boundSignature ? "Approval queues erasure for this storage generation. Job status reports when eligible versions have been verified deleted." :
        isMediaVersionErasure(erasure) ? "Approval queues version deletion. Job status shows when eligible versions have been verified absent." :
        globalErasure ? "Approval can permanently erase these preferences after the service rechecks eligibility and holds." :
          "Approval can permanently remove eligible saved addresses and historical copies after the service rechecks retention and holds. Required purchase evidence may be retained."}</p>
    </div>}
    <Button type="button" onClick={() => { approve.mutate(); }} disabled={!canDecide || deciding || (orderEmail && !emailTerms) || (broadcastAction && !validBroadcast) || (!!cashAction && !cashEvidence) || (erasure !== undefined && !erasureTerms)}>Approve</Button>
    <label><span>Rejection reason</span><input value={reason} onChange={(event) => { setReason(event.target.value); }} minLength={8} maxLength={500} /></label>
    <Button type="button" variant="secondary" onClick={() => { reject.mutate(); }} disabled={reason.trim().length < 8 || !canDecide || deciding || (erasure !== undefined && !erasureAuthority)}>Reject</Button>
    {approve.isError || reject.isError ? <p role="alert">{operationErrorMessage(approve.error ?? reject.error)}</p> : null}
  </div></details>;
}

function advertisingCashAction(change: AdminOperationChange) {
  if (change.command.domain !== "POLICY") return undefined;
  const action = change.command.action;
  return action === advertisingCashReceiptAction || action === advertisingCashAdjustmentAction || action===advertisingCashNettingAction || action===advertisingZeroCashAction || action===advertisingSplitCreditAction || action===advertisingSplitDebitAction || action===advertisingFeeTaxAction || action===geographicAllocationAction ? action : undefined;
}

function erasureAction(change: AdminOperationChange): ErasureAction | undefined {
  return change.command.domain === "POLICY" ? erasureActions.find(action => action === change.command.action) : undefined;
}

function operationLabel(change: AdminOperationChange) {
  const cashAction = advertisingCashAction(change);
  if(cashAction===geographicAllocationAction)return "Attribute verified geographic advertising revenue";
  if(cashAction===advertisingFeeTaxAction)return "Review advertising source fees and taxes";
  if(cashAction===advertisingSplitCreditAction)return "Reconcile split-credit advertising settlement";
  if(cashAction===advertisingSplitDebitAction)return "Record physical split-credit debit";
  if(cashAction===advertisingZeroCashAction)return "Reconcile no-transfer advertising settlement";
  if (cashAction) return cashAction === advertisingCashAdjustmentAction ? "Reconcile advertising cash debit adjustment" : cashAction===advertisingCashNettingAction ? "Reconcile advertising netted deposit" : "Reconcile advertising cash receipt";
  if (isVendorBankReplacement(change)) return "Replace vendor bank destination";
  if (isVendorBoostRateChange(change)) return "Publish vendor Boost rate";
  if (change.command.domain === "SUPPORT" && change.command.action === publishOrderEmailAction) return "Publish order email template";
  if (change.command.domain === "SUPPORT" && change.command.action === scheduleBroadcastAction) return "Schedule segmented push";
  if (change.command.domain === "SUPPORT" && change.command.action === cancelBroadcastAction) return "Cancel segmented push";
  const action = erasureAction(change);
  if (action === notificationPreferenceErasureAction) return "Erase saved notification preferences";
  if (action) return erasureLabels[action];
  return <code>{change.command.action}</code>;
}

function parsePayload(value: string): Record<string, unknown> | null {
  try {
    const parsed: unknown = JSON.parse(value);
    if (!isRecord(parsed) || containsSensitiveField(parsed)) return null;
    return parsed;
  } catch {
    return null;
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function containsSensitiveField(value: unknown): boolean {
  if (Array.isArray(value)) return value.some(containsSensitiveField);
  if (!isRecord(value)) return false;
  return Object.entries(value).some(([key, child]) => /password|token|secret/i.test(key) || containsSensitiveField(child));
}

function operationErrorMessage(error: Error | null): string {
  return error instanceof APIError ? `${error.message} Reference: ${error.correlationID}` : "The operation could not be completed. Check your connection and try again.";
}

function readable(value: string): string {
  return value.toLowerCase().split("_").map((word) => (word[0]?.toUpperCase() ?? "") + word.slice(1)).join(" ");
}
