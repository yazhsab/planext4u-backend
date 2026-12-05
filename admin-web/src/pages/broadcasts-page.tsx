import { useRef, useState, type SubmitEvent } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, LockKeyhole } from "lucide-react";
import { Link, useOutletContext } from "react-router";

import { submitOperation, type AdminOperationInput, type AdminSession } from "../api/client";
import { cancelBroadcastAction, getBroadcastAudiences, getBroadcasts, scheduleBroadcastAction, validBroadcastCopy, type BroadcastSummary } from "../api/segmented-push";
import { Badge } from "../components/badge";
import { Button } from "../components/button";
import { allows, field } from "../components/governed-form";
import { StatePanel } from "../components/state-panel";
import { indiaDateTime } from "../india";
import "./email-deliveries-page.css";

export function BroadcastsPage() {
  const session = useOutletContext<AdminSession>();
  if (session.selected_country !== "IN" || !session.navigation.some((item) => item.path === "/support/broadcasts")) {
    return <StatePanel icon={LockKeyhole} title="Broadcast access unavailable" message="This workspace requires India Communications access." />;
  }
  const scope = [session.subject_id, session.selected_country, session.policy_revision, session.global_policy_revision].join(":");
  return <BroadcastWorkspace key={scope} scope={scope} session={session} />;
}

function useProposal(session: AdminSession) {
  const queryClient = useQueryClient();
  const attempt = useRef<{fingerprint: string; correlation: string; target: string} | undefined>(undefined);
  const mutation = useMutation({
    mutationFn: ({input, correlation}: {input: AdminOperationInput; correlation: string}) =>
      submitOperation(input, session.csrf_token, correlation),
    onSuccess: () => { void queryClient.invalidateQueries({queryKey: ["admin", "operations"]}); },
  });
  function submit(input: AdminOperationInput) {
    if (mutation.isPending || mutation.isSuccess) return;
    const fingerprint = JSON.stringify(input);
    if (attempt.current?.fingerprint !== fingerprint) {
      attempt.current = {fingerprint, target: input.target_id || crypto.randomUUID(), correlation: `admin-web-${crypto.randomUUID()}`};
    }
    mutation.mutate({input: {...input, target_id: attempt.current.target}, correlation: attempt.current.correlation});
  }
  return {mutation, submit};
}

function BroadcastWorkspace({scope, session}: {scope: string; session: AdminSession}) {
  const [pages, setPages] = useState<(string | undefined)[]>([undefined]);
  const before = pages.at(-1);
  const history = useQuery({
    queryKey: ["admin", "broadcasts", scope, before], gcTime: 0,
    queryFn: ({signal}) => getBroadcasts(before, signal),
  });
  const canPublish = session.capabilities.includes("admin.support.manage") && allows(session, "COMMUNICATIONS", "PUBLISH");
  const fresh = session.assurance.fresh_auth && session.assurance.mfa_satisfied;
  return <div className="page-stack management-workspace order-email-workspace">
    <header className="page-header">
      <div><h1>Broadcasts</h1><p className="page-intro">Send a marketing push to an approved India audience.</p></div>
      <Button variant="secondary" onClick={() => { void history.refetch(); }}>Refresh activity</Button>
    </header>
    {canPublish && <BroadcastComposer scope={scope} session={session} fresh={fresh} />}
    <section className="panel" aria-labelledby="broadcast-history-title">
      <h2 id="broadcast-history-title">Approved activity</h2>
      {history.isPending ? <p role="status">Loading broadcasts…</p>
        : history.isError ? <StatePanel icon={AlertTriangle} title="Broadcast history unavailable" message="Try loading activity again." actionLabel="Retry" onAction={() => { void history.refetch(); }} />
        : history.data.items.length === 0 ? <p>Approved broadcasts will appear here with their delivery counts.</p>
        : history.data.items.map((item) => <BroadcastActivity key={item.id} item={item} session={session} canPublish={canPublish && fresh} />)}
      <BroadcastPaging pages={pages} next={history.data?.next_before} setPages={setPages} label="activity" />
    </section>
  </div>;
}

function BroadcastComposer({scope, session, fresh}: {scope: string; session: AdminSession; fresh: boolean}) {
  const [pages, setPages] = useState<(string | undefined)[]>([undefined]);
  const [selectedID, setSelectedID] = useState("");
  const [subject, setSubject] = useState("");
  const [body, setBody] = useState("");
  const [message, setMessage] = useState("");
  const {mutation, submit} = useProposal(session);
  const before = pages.at(-1);
  const audiences = useQuery({
    queryKey: ["admin", "broadcast-audiences", scope, before], gcTime: 0,
    queryFn: ({signal}) => getBroadcastAudiences(before, signal),
  });
  const audience = audiences.data?.items.find((item) => item.id === selectedID);
  function propose(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!fresh || audiences.isFetching || !audience || !validBroadcastCopy(subject, body)) {
      setMessage("Select a current audience and enter a short title and message.");
      return;
    }
    const form = new FormData(event.currentTarget);
    const schedule = field(form, "schedule");
    const date = schedule ? new Date(`${schedule}:00+05:30`) : undefined;
    if (date && !Number.isFinite(date.valueOf())) {
      setMessage("Choose a valid India date and time.");
      return;
    }
    setMessage("");
    submit({domain: "SUPPORT", action: scheduleBroadcastAction, target_id: "", reason: field(form, "reason"),
      payload: {audience_id: audience.id, audience_revision: audience.revision, membership_revision: audience.membership_revision,
        subject, body, scheduled_at: date?.toISOString().replace(".000Z", "Z") ?? ""}});
  }
  return <section className="panel">
    <h2>New broadcast</h2>
    <p>Only opted-in recipients with an enabled push preference can receive it. Approval locks the listed audience revision.</p>
    {!fresh && <Link to="/login?reauth=mfa">Refresh MFA to request approval</Link>}
    <form className="franchise-form order-email-form" onSubmit={propose} onChange={() => { setMessage(""); mutation.reset(); }}>
      <label htmlFor="broadcast-audience">Audience
        <select id="broadcast-audience" required value={selectedID} onChange={(event) => { setSelectedID(event.target.value); }} disabled={audiences.isPending}>
          <option value="">Select an approved audience</option>
          {audiences.data?.items.map((item) => <option key={item.id} value={item.id}>{item.name} · generation {item.membership_revision}</option>)}
        </select>
      </label>
      {audiences.isError && <p role="alert">Audiences are temporarily unavailable.</p>}
      {audiences.data?.items.length === 0 && <p>No active, computed audiences are available.</p>}
      <BroadcastPaging pages={pages} next={audiences.data?.next_before} label="audiences" setPages={(value) => {
        setSelectedID(""); setPages(value);
      }} />
      <label>Push title<input required maxLength={120} value={subject} onChange={(event) => { setSubject(event.target.value); }} /></label>
      <label>Push message<input required maxLength={500} value={body} onChange={(event) => { setBody(event.target.value); }} /></label>
      {(subject || body) && <div className="order-email-preview" aria-label="Push preview"><strong>{subject}</strong><p>{body}</p></div>}
      <label>Schedule in India time, optional<input name="schedule" type="datetime-local" /></label>
      <label>Approval reason<textarea required minLength={8} maxLength={500} name="reason" /></label>
      <Button type="submit" disabled={!fresh || !audience || audiences.isFetching || mutation.isPending || mutation.isSuccess}>Request independent approval</Button>
      {message && <p role="alert">{message}</p>}
      <ProposalStatus pending={mutation.isPending} success={mutation.isSuccess} error={mutation.error} />
    </form>
  </section>;
}

function BroadcastActivity({item, session, canPublish}: {item: BroadcastSummary; session: AdminSession; canPublish: boolean}) {
  const {mutation, submit} = useProposal(session);
  const expired = Date.parse(item.expires_at) <= Date.now();
  return <details className="approval-actions order-email-version">
    <summary>{item.subject} · {indiaDateTime.format(new Date(item.due_at))} {item.cancelled ? <Badge tone="neutral">Cancelled</Badge>
      : expired ? <Badge tone="neutral">Ended</Badge> : null}</summary>
    <div className="broadcast-activity">
      <div className="order-email-preview"><p>{item.body}</p></div>
      <dl className="email-review-summary">
        <div><dt>Audience members</dt><dd>{item.member_count}</dd></div>
        <div><dt>Audience generation</dt><dd>{item.membership_revision}</dd></div>
        <div><dt>Devices</dt><dd>{item.targets}</dd></div>
        <div><dt>Pending</dt><dd>{item.pending}</dd></div>
        <div><dt>Provider accepted</dt><dd>{item.accepted}</dd></div>
        <div><dt>Suppressed</dt><dd>{item.suppressed}</dd></div>
        <div><dt>Failed</dt><dd>{item.failed}</dd></div>
        <div><dt>Outcome unknown</dt><dd>{item.unknown}</dd></div>
        <div><dt>Stopped before dispatch</dt><dd>{item.stopped}</dd></div>
      </dl>
      {canPublish && !expired && !item.cancelled && item.pending > 0 && <form className="franchise-form order-email-form" onSubmit={(event) => {
        event.preventDefault();
        const data = new FormData(event.currentTarget);
        submit({domain: "SUPPORT", action: cancelBroadcastAction, target_id: item.id, reason: field(data, "reason"), payload: {}});
      }} onChange={() => { mutation.reset(); }}>
        <label>Cancellation reason<textarea required name="reason" minLength={8} maxLength={500} /></label>
        <Button type="submit" variant="secondary" disabled={mutation.isPending || mutation.isSuccess}>Request cancellation</Button>
        <ProposalStatus pending={mutation.isPending} success={mutation.isSuccess} error={mutation.error} />
      </form>}
    </div>
  </details>;
}

function BroadcastPaging({pages, next, setPages, label}: {
  pages: (string | undefined)[]; next?: string; setPages: (value: (string | undefined)[]) => void; label: string;
}) {
  if (pages.length < 2 && !next) return null;
  return <div className="pagination">
    <Button type="button" variant="secondary" disabled={pages.length < 2} onClick={() => { setPages(pages.slice(0, -1)); }}>Previous {label}</Button>
    <Button type="button" variant="secondary" disabled={!next} onClick={() => { setPages([...pages, next]); }}>More {label}</Button>
  </div>;
}

function ProposalStatus({pending, success, error}: {pending: boolean; success: boolean; error: Error | null}) {
  if (error) return <p role="alert">{error.message}</p>;
  if (success) return <p role="status">Submitted for independent approval. <Link to="/operations">Open Operations</Link></p>;
  if (pending) return <p role="status">Submitting request…</p>;
  return null;
}
