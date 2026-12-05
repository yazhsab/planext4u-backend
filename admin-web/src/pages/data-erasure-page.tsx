import {useEffect, useRef, useState, type SubmitEvent} from "react";
import {useQuery, useQueryClient} from "@tanstack/react-query";
import {Link, useOutletContext} from "react-router";
import {APIError, submitOperation, type AdminOperationInput, type AdminSession} from "../api/client";
import {
  boundDeliverySignatureErasureAction, boundSignatureRecoveryAction, canManageErasure, erasureActions, erasureLabels, erasureTerms, getErasureWorkspace, notificationPreferenceErasureAction,
  isErasureSubject, parseErasurePayload, previewErasure, privateMediaErasureAction, readyIdentityDocumentErasureAction, savedAddressErasureAction, subjectPattern, unusedDeliverySignatureErasureAction,
  signatureRecoveryFields, photoRecoveryFields, boundPhotoRecoveryAction, deliveryPhotoFields, unusedDeliveryPhotoTombstoneAction, boundDeliveryPhotoErasureAction,
  type ErasureAction, type ErasureJurisdiction, type ErasurePreview, type ErasureTerms, type ErasureWorkspace, type MediaVersionNamespace, type MediaVersionStorage,
} from "../api/data-erasure";
import {Button} from "../components/button";

export function DataErasurePage() {
  const session = useOutletContext<AdminSession>();
  const scope = session.selected_country;
  const mayRead = session.capabilities.includes("admin.policy.manage") && session.permissions?.some(permission => permission.section === "PROGRAM_SETUP" && permission.action === "READ" && permission.allowed);
  if (!mayRead || (scope !== "IN" && scope !== "NG")) return <section className="panel management-section"><h1>Data erasure</h1><p>This registry is unavailable for your role or selected country.</p></section>;
  return <CountryErasure key={`${session.subject_id}:${scope}:${session.assurance.auth_time}:${String(session.policy_revision ?? "unknown")}:${String(session.global_policy_revision ?? "unknown")}`} country={scope} session={session} />;
}

function CountryErasure({country, session}: {country: "IN" | "NG"; session: AdminSession}) {
  const [requestedScope, setRequestedScope] = useState<ErasureJurisdiction>(country);
  const canRequestGlobal = country === "IN" && session.capabilities.includes("admin.country.global") && session.allowed_countries.includes("IN");
  const scope = canRequestGlobal ? requestedScope : country;
  const query = useQuery({
    queryKey: ["admin", "erasure-registry", session.subject_id, country, scope, session.assurance.auth_time, session.policy_revision, session.global_policy_revision],
    queryFn: ({signal}) => getErasureWorkspace(scope, signal), retry: false, gcTime: 0,
  });
  const fresh = session.assurance.fresh_auth && session.assurance.mfa_satisfied;
  return <div className="workspace-page">
    <section className="panel management-section" aria-labelledby="data-erasure-title">
      <div className="section-heading"><div><p className="eyebrow">Privacy operations</p><h1 id="data-erasure-title">Data erasure review</h1><p>Review retention policy, active holds, and observations from participating services.</p></div></div>
      <p><strong>Review only.</strong> A preview does not authorize or execute deletion.</p>
      {canRequestGlobal && <label>Jurisdiction<select value={scope} onChange={event => {setRequestedScope(event.target.value === "GLOBAL" ? "GLOBAL" : country);}}><option value={country}>{country} · Country records</option><option value="GLOBAL">Account-wide records</option></select></label>}
      {query.isPending && <p role="status">Loading the registry…</p>}
      {query.isError && <p role="alert">{query.error instanceof APIError && query.error.status === 404 ? "The erasure registry is disabled in this environment." : query.error instanceof APIError && query.error.status === 403 ? "You do not have access to this jurisdiction." : "The registry could not be verified. Refresh to try again."}</p>}
      {query.isError && (!(query.error instanceof APIError) || query.error.status >= 500) && <Button variant="secondary" onClick={() => {void query.refetch();}}>Refresh registry</Button>}
      {query.data && !query.isError && <WorkspaceSummary workspace={query.data}/>}
    </section>
    {query.data && !query.isError && (fresh ? <AccountPreview key={scope} scope={scope} csrf={session.csrf_token}/> : <section className="panel management-section"><h2>Account preview</h2><p>Refresh multi-factor authentication to preview an account.</p><a href="/login?reauth=mfa">Refresh verification</a></section>)}
    {erasureActions.map(action => {
      const terms = query.data && !query.isError && canManageErasure(session, action) ? erasureTerms(query.data, action) : undefined;
      return terms && <ErasureRequest key={`${action}:${scope}:${String(terms.payload.expected_revision)}:${terms.payload.evidence_id}`} session={session} action={action} terms={terms}/>;
    })}
  </div>;
}

function WorkspaceSummary({workspace}: {workspace: ErasureWorkspace}) {
  const rules = new Map(workspace.policy_active && workspace.evidence_reference_current ? workspace.policy?.rules.map(rule => [rule.field_id, rule.decision]) : undefined);
  return <>
    <p>{workspace.jurisdiction} · Catalog version {workspace.catalog_version} · Registry revision {workspace.revision}</p>
    <p>{workspace.policy_active ? "Retention policy is active." : "No active retention policy."} {workspace.evidence_reference_current ? "Registered evidence is current." : "No current evidence reference."}</p>
    <details><summary>Review data categories and required checks ({workspace.fields.length})</summary>
      <ul>{workspace.fields.map(field => <li key={field.id}><strong>{displayField(field.id)}</strong> · {field.owner} · {ruleLabel(field.id, rules.get(field.id))}{field.authority_protected && " · Protected authority"}<br/><small>{field.required_checks.map(displayCode).join(" · ")}</small></li>)}</ul>
    </details>
  </>;
}

function ruleLabel(field: string, decision?: "REVIEW" | "RETAIN" | "ERASE") {
  if (decision === "ERASE") return field === "notification.preferences" ? "Registered notification preference erasure rule" : "Registered erasure rule";
  return decision === "RETAIN" ? "Registered retain rule" : "Review required";
}

type PendingErasureRequest = {input: AdminOperationInput; correlation: string};
const erasureDetails: Record<ErasureAction, {description: string; scope: string}> = {
  [boundDeliveryPhotoErasureAction]: {
    description: "Use an existing unused-photo reservation and the exact storage generation. A different administrator can approve a job to erase both the uploaded original and its processed copy. The worker rechecks current authority, retention, holds and delivery evidence before deleting storage versions. Approval alone does not confirm deletion.",
    scope: "both original and processed storage versions of the reserved unused delivery photo",
  },
  [unusedDeliveryPhotoTombstoneAction]: {
    description: "Use the exact completed product order, delivery and photo identifiers. Independent approval disables new media links for one eligible unused photo after current retention and hold checks. Storage deletion still requires separate verification. The photo used as delivery evidence is retained.",
    scope: "one unused delivery photo; original and derived storage deletion remains unverified",
  },
  [notificationPreferenceErasureAction]: {
    description: "Approval by a different authorized administrator can permanently erase only this account’s saved notification preferences. The service rechecks effective deletion, current policy and holds before execution.",
    scope: "saved notification preferences",
  },
  [savedAddressErasureAction]: {
    description: "Independent approval can remove eligible saved addresses and historical address copies. Required purchase evidence can be retained separately. Active purchases, bookings and deliveries can block erasure.",
    scope: "saved addresses and eligible historical copies",
  },
  [privateMediaErasureAction]: {
    description: "Independent approval queues version erasure for initial identity document uploads and uploads that expired before scanning. The worker checks each version’s retention and legal hold before deletion.",
    scope: "initial and first-expired identity document originals",
  },
  [readyIdentityDocumentErasureAction]: {
    description: "Independent approval queues version erasure for ready identity document originals with no retained vendor or rider references. The worker rechecks those references, retention and legal holds before deletion.",
    scope: "unreferenced ready identity document originals",
  },
  [unusedDeliverySignatureErasureAction]: {
    description: "Use the rider’s account identifier. Independent approval queues version erasure for unused signature originals from completed deliveries. Required delivery evidence is retained. The worker rechecks delivery records, retention and legal holds before deletion.",
    scope: "unused signature originals from completed deliveries",
  },
  [boundDeliverySignatureErasureAction]: {
    description: "Use the rider’s account identifier and the exact provisioned storage generation. Independent approval queues erasure of eligible unused signatures from completed deliveries. The worker rechecks delivery records, retention and legal holds before deletion.",
    scope: "unused signatures in the specified storage generation",
  },
  [boundSignatureRecoveryAction]: {
    description: "Use the exact receipt and checkpoint details from the independently retained restore record. A different administrator reviews the asset and prepares a reservation. The scope stays quarantined until the worker and restore checks complete.",
    scope: "the exact quarantined signature receipt",
  },
  [boundPhotoRecoveryAction]: {
    description: "Use the exact photo receipt and checkpoint from the independently retained restore record. A different administrator reviews both storage copies and reserves recovery. The scope stays quarantined until separate execution and reconciliation complete.",
    scope: "the exact quarantined original and processed photo receipt",
  },
};

function ErasureRequest({session, action, terms}: {session: AdminSession; action: ErasureAction; terms: ErasureTerms}) {
  const queryClient = useQueryClient();
  const pending = useRef<PendingErasureRequest | null>(null);
  const request = useRef<AbortController | null>(null);
  const [phase, setPhase] = useState<"idle" | "sending" | "uncertain" | "sent">("idle");
  const [message, setMessage] = useState("");
  const recovery = action === boundSignatureRecoveryAction || action === boundPhotoRecoveryAction;
  const recoveryFields = action === boundPhotoRecoveryAction ? photoRecoveryFields : signatureRecoveryFields;
  const boundSignature = action === boundDeliverySignatureErasureAction || recovery;
  const boundPhoto = action === boundDeliveryPhotoErasureAction;
  const photo = action === unusedDeliveryPhotoTombstoneAction || boundPhoto;
  useEffect(() => () => {
    request.current?.abort();
    request.current = null;
    pending.current = null;
  }, []);

  async function submit(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!canManageErasure(session, action) || request.current || phase === "sent") return;
    const form = event.currentTarget;
    const retry = pending.current !== null;
    let command = pending.current;
    setMessage("");
    if (!command) {
      const values = new FormData(form);
      const subject = values.get("target");
      const reason = values.get("reason");
      if (typeof subject !== "string" || !isErasureSubject(action, subject)) {
        setMessage("Enter the exact account identifier.");
        return;
      }
      const storage = boundSignature || boundPhoto ? {namespace_id: values.get("namespace_id"), descriptor_sha256: values.get("descriptor_sha256")} : {};
      const incident = recovery ? Object.fromEntries(recoveryFields.map(([key]) => {
        const value = values.get(key);
        return [key, key === "source_generation" && typeof value === "string" && /^[1-9][0-9]*$/.test(value) ? Number(value) : value];
      })) : {};
      const photoScope = photo ? {...Object.fromEntries(deliveryPhotoFields.map(([key]) => [key, values.get(key)])), expected_asset_revision: boundPhoto ? 4 : 3, ...(boundPhoto ? {reservation_change_id: values.get("reservation_change_id")} : {})} : {};
      const payload = parseErasurePayload(action, {...terms.payload, ...storage, ...incident, ...photoScope});
      if (!payload) {
        setMessage(boundPhoto ? "Enter the exact photo reservation, storage generation, fingerprint and delivery identifiers." : photo ? "Enter the exact delivery, order, customer and two different photo identifiers." : recovery ? "Enter the exact restore incident and receipt identifiers, generation and lowercase SHA-256 values." :
          boundSignature ? "Enter the exact storage generation ID and lowercase SHA-256 fingerprint." : "The erasure policy terms could not be verified.");
        return;
      }
      if (typeof reason !== "string" || reason.trim().length < 8 || reason.trim().length > 500 || values.get("review_scope") !== "on") {
        setMessage("Add a reason between 8 and 500 characters and confirm the scope.");
        return;
      }
      command = {
        input: {domain: "POLICY", action, target_id: subject, reason: reason.trim(), payload},
        correlation: `admin-web-${crypto.randomUUID()}`,
      };
      pending.current = command;
      form.reset();
    }
    const controller = new AbortController();
    request.current = controller;
    setPhase("sending");
    try {
      const {input, correlation} = command;
      const change = await submitOperation(input, session.csrf_token, correlation, controller.signal);
      if (controller.signal.aborted) return;
      const result = change.command;
      const received = parseErasurePayload(action, result.payload);
      if (change.requested_by !== session.subject_id || change.country !== session.selected_country || change.risk !== "HIGH" ||
        result.domain !== input.domain || result.action !== input.action || result.target_id !== input.target_id ||
        result.reason !== input.reason || result.correlation_id !== correlation ||
        !received || Object.entries(received).some(([field, value]) => input.payload[field] !== value)) {
        throw new Error("Unmatched erasure request");
      }
      pending.current = null;
      setPhase("sent");
      setMessage(change.status === "PENDING_APPROVAL" ? "Request submitted for independent approval." : "This request already has a decision.");
      void queryClient.invalidateQueries({queryKey: ["admin", "operations"]});
    } catch (error) {
      if (controller.signal.aborted) return;
      if (!retry && error instanceof APIError && [400, 401, 403, 404, 409, 422].includes(error.status)) {
        pending.current = null;
        setPhase("idle");
        setMessage("The request was declined. Refresh the registry and verify your authority and account details.");
        void queryClient.invalidateQueries({queryKey: ["admin", "erasure-registry"]});
      } else {
        setPhase("uncertain");
        setMessage("The request outcome could not be confirmed. Review Operations or retry the original request.");
      }
    } finally {
      if (request.current === controller) request.current = null;
    }
  }

  const title = `Request ${erasureLabels[action]}`;
  const scopeLabel = terms.payload.jurisdiction === "GLOBAL" ? "Global" : terms.payload.jurisdiction;
  return <section className="panel management-section" aria-labelledby={`request-${action}`}>
    <h2 id={`request-${action}`}>{title}</h2>
    <p>{erasureDetails[action].description}</p>
    <p>{scopeLabel} policy revision {terms.payload.expected_revision}. Enter the exact account ID and keep personal details out of the reason.</p>
    {terms.retentionDays !== undefined && <p>Approved minimum retention is {terms.retentionDays} days.</p>}
    <form aria-label={title} autoComplete="off" className="franchise-form" onChange={() => {if (phase === "idle") setMessage("");}} onSubmit={event => {void submit(event);}} noValidate>
      {phase !== "sent" && <>
        <label>Account identifier for erasure<input name="target" required maxLength={128} autoComplete="off" autoCapitalize="none" spellCheck={false} disabled={phase !== "idle"}/></label>
        {photo && <>
          {deliveryPhotoFields.map(([key, label]) => <label key={key}>{label}<input name={key} required maxLength={36}
            autoComplete="off" autoCapitalize="none" spellCheck={false} disabled={phase !== "idle"}/></label>)}
          <p>Reviewed unused photo revision: {boundPhoto ? 4 : 3}. Approval does not confirm physical storage deletion.</p>
          {boundPhoto && <label>Existing photo reservation ID<input name="reservation_change_id" required maxLength={71} autoComplete="off" autoCapitalize="none" spellCheck={false} disabled={phase !== "idle"}/></label>}
        </>}
        {(boundSignature || boundPhoto) && <>
          <label>Storage generation ID<input name="namespace_id" required maxLength={128} autoComplete="off" autoCapitalize="none" spellCheck={false} disabled={phase !== "idle"}/></label>
          <label>Storage descriptor SHA-256<input name="descriptor_sha256" required maxLength={128} autoComplete="off" autoCapitalize="none" spellCheck={false} disabled={phase !== "idle"}/></label>
        </>}
        {recovery && recoveryFields.map(([key, label, maxLength]) => <label key={key}>{label}<input name={key} required
          inputMode={key === "source_generation" ? "numeric" : "text"} maxLength={maxLength} autoComplete="off" autoCapitalize="none"
          spellCheck={false} disabled={phase !== "idle"}/></label>)}
        <label>Approval reason<textarea name="reason" required minLength={8} maxLength={500} autoComplete="off" disabled={phase !== "idle"}/></label>
        <label className="checkbox-label"><input name="review_scope" type="checkbox" required disabled={phase !== "idle"}/>{boundPhoto ? "I reviewed the existing reservation, both storage copies and the retained delivery evidence." : photo ? "I reviewed this unused photo, retained delivery evidence and the pending storage verification." : <>I reviewed the account and {erasureDetails[action].scope} scope.</>}</label>
        <Button type="submit" disabled={phase === "sending"}>{phase === "sending" ? "Submitting…" : phase === "uncertain" ? "Retry original erasure request" : "Request independent approval"}</Button>
      </>}
      {message && <p role={phase === "sent" ? "status" : "alert"}>{message} {phase !== "idle" && <Link to="/operations">Review privileged operations</Link>}</p>}
    </form>
  </section>;
}

function AccountPreview({scope, csrf}: {scope: ErasureJurisdiction; csrf: string}) {
  const request = useRef<AbortController | null>(null);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<ErasurePreview | null>(null);
  const [error, setError] = useState("");
  useEffect(() => () => {request.current?.abort(); request.current = null;}, []);

  async function submit(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    if (request.current) return;
    const form = event.currentTarget;
    const subject = new FormData(form).get("subject_id");
    setResult(null);
    setError("");
    if (typeof subject !== "string" || !subjectPattern.test(subject)) {
      setError("Enter the exact account identifier.");
      return;
    }
    const controller = new AbortController();
    request.current = controller;
    setBusy(true);
    form.reset();
    try {
      const next = await previewErasure(scope, subject, csrf, controller.signal);
      if (!controller.signal.aborted) setResult(next);
    } catch (cause) {
      if (controller.signal.aborted) return;
      setError(cause instanceof APIError && cause.status === 403 ? "The request needs current jurisdiction access and fresh MFA." : "The preview could not be verified. Enter the account identifier and try again.");
    } finally {
      if (request.current === controller) {
        request.current = null;
        setBusy(false);
      }
    }
  }

  return <section className="panel management-section" aria-labelledby="erasure-preview-title">
    <h2 id="erasure-preview-title">Account preview</h2>
    <p>Use the account’s opaque identifier for a one-time check. Enter only the ID.</p>
    <form aria-label="Preview account erasure" className="franchise-form" autoComplete="off" onSubmit={event => {void submit(event);}}>
      <label>Account identifier<input name="subject_id" autoComplete="off" spellCheck={false} autoCapitalize="none" maxLength={128} required disabled={busy} onInput={() => {setResult(null); setError("");}} /></label>
      <Button type="submit" disabled={busy}>{busy ? "Checking records…" : "Preview retention decisions"}</Button>
    </form>
    {busy && <p role="status">Checking policy, holds and available source records…</p>}
    {error && <p role="alert">{error}</p>}
    {result && <><Button variant="secondary" onClick={() => {setResult(null);}}>Clear preview</Button><PreviewResult result={result}/></>}
  </section>;
}

function PreviewResult({result}: {result: ErasurePreview}) {
  return <div className="management-section">
    <h3>Review results</h3>
    <p role="status">{result.source_facts === "PARTIAL" ? "Some source observations are available." : "Registry-only preview. No source observations were verified."}</p>
    <p>Registry checked <DateValue value={result.checked_at}/>. No data was deleted.</p>
    <ul>{result.findings.map(finding => <li key={finding.field_id}><strong>{displayField(finding.field_id)}</strong> · {displayCode(finding.decision)} · {displayCode(finding.reason)}</li>)}</ul>
    <IdentityEvidence observation={result.identity_source_assessment}/>
    {result.jurisdiction !== "GLOBAL" && <MediaEvidence observation={result.media_source_assessment}/>}
  </div>;
}

function IdentityEvidence({observation}: {observation: ErasurePreview["identity_source_assessment"]}) {
  return <section aria-label="Identity observations"><h4>Identity</h4>
    {observation?.state === "OBSERVED" ? <>
      <p>Observed <DateValue value={observation.facts.observed_at}/>.</p>
      {observation.facts.deletion_lifecycle && <p>Request lifecycle: {displayCode(observation.facts.deletion_lifecycle.state)}. This status does not confirm physical deletion.</p>}
      <ul>{observation.facts.fields.map(field => <li key={field.field_id}>{displayField(field.field_id)} · {field.present ? "Recorded by identity" : "No matching record observed"}{field.blockers.length > 0 && " · Live sessions still observed"}</li>)}</ul>
    </> : <p>{observation?.state === "NOT_FOUND" ? "No matching identity record was available in this scope." : "Identity observations are unavailable."}</p>}
  </section>;
}

function MediaEvidence({observation}: {observation: ErasurePreview["media_source_assessment"]}) {
  if (observation?.state !== "OBSERVED") return <section aria-label="Private media observations"><h4>Private media</h4><p>Media observations are unavailable.</p></section>;
  const {inventory, storage, version_storage: versions, version_namespace: namespaces, observed_at: observedAt} = observation.facts;
  return <section aria-label="Private media observations"><h4>Private media</h4>
    <p>Observed <DateValue value={observedAt}/>. {inventory.asset_rows} private records in the {inventory.truncated ? "bounded inventory (more may exist)" : "current inventory"}.</p>
    <ul>
      <li>{inventory.ready} ready · {inventory.pending_upload} awaiting upload · {inventory.pending_scan} awaiting scan · {inventory.rejected} rejected · {inventory.expired} expired</li>
      <li>{inventory.resource_bound} linked to resources · {inventory.tombstoned} tombstoned · {inventory.cleanup_pending} pending cleanup</li>
      <li>{storage.sampled_rows} current objects checked or attempted · {storage.present} present · {storage.missing_current} reported missing · {storage.unverified} unverified</li>
      <li>{storage.active_retention} with active retention · {storage.elapsed_retention} with elapsed retention · {storage.retention_unverified} with retention unverified</li>
      <li>{storage.legal_hold_on} with a provider hold · {storage.legal_hold_off} explicitly without a provider hold · {storage.legal_hold_unverified} with provider hold status unverified</li>
    </ul>
    {versions && <VersionStorageEvidence versions={versions}/>}
    {namespaces && <VersionNamespaceEvidence sample={namespaces}/>}
    {!versions && !namespaces && <p>This sample does not verify older storage versions, other services’ records, or physical deletion.</p>}
  </section>;
}

function VersionStorageEvidence({versions}: {versions: MediaVersionStorage}) {
  return <section className="media-version-observation" aria-label="Historical storage versions">
    <h5>Historical storage versions</h5>
    {versions.sampled_rows === 0 ? <p>No exact object keys were sampled for version history.</p> : <>
      <p>Provider version listings sampled {versions.sampled_rows} {versions.sampled_rows === 1 ? "exact object key" : "exact object keys"}.</p>
      <dl>
        <div><dt>Keys with data versions</dt><dd>{versions.with_data}</dd></div>
        <div><dt>Keys with delete markers only</dt><dd>{versions.markers_only}</dd></div>
        <div><dt>Empty listings</dt><dd>{versions.observed_empty}</dd></div>
        <div><dt>Incomplete version listings</dt><dd>{versions.truncated}</dd></div>
        <div><dt>Keys on unversioned storage</dt><dd>{versions.unversioned}</dd></div>
        <div><dt>Unverified listings</dt><dd>{versions.unverified}</dd></div>
      </dl>
      <p>Delete markers can hide the current object. An empty listing describes only what the provider returned for that sampled key.</p>
    </>}
    <p>This is a read-only sample. Physical erasure requires separate verification.</p>
  </section>;
}

function VersionNamespaceEvidence({sample}: {sample: MediaVersionNamespace}) {
  return <section className="media-version-observation" aria-label="Original and derived storage versions">
    <h5>Original and derived storage versions</h5>
    {sample.sampled_rows === 0 ? <p>No asset namespaces were sampled.</p> : <>
      <p>{sample.sampled_rows} media {sample.sampled_rows === 1 ? "record sampled" : "records sampled"}. Counts describe records. One record can appear in several findings.</p>
      <dl>
        <div><dt>Complete provider listings</dt><dd>{sample.complete}</dd></div>
        <div><dt>Listings cut short</dt><dd>{sample.truncated}</dd></div>
        <div><dt>Records on unversioned storage</dt><dd>{sample.unversioned}</dd></div>
        <div><dt>Unavailable listings</dt><dd>{sample.unavailable}</dd></div>
        <div><dt>Records with original data</dt><dd>{sample.original_data}</dd></div>
        <div><dt>Records with saved derivative data</dt><dd>{sample.recorded_derivative_data}</dd></div>
        <div><dt>Records with additional derivative data</dt><dd>{sample.additional_derivative_data}</dd></div>
        <div><dt>Records with delete markers</dt><dd>{sample.delete_markers}</dd></div>
        <div><dt>Records with unexpected paths</dt><dd>{sample.unexpected_paths}</dd></div>
      </dl>
    </>}
    <p>The read-only listing does not establish retention eligibility or physical deletion.</p>
  </section>;
}

function DateValue({value}: {value: string}) {return <time dateTime={value}>{new Date(value).toLocaleString()}</time>;}
function displayCode(value: string) {const plain = value.toLowerCase().replaceAll("_", " "); return plain.charAt(0).toUpperCase() + plain.slice(1);}
function displayField(value: string) {return displayCode(value.replaceAll(".", " — "));}
