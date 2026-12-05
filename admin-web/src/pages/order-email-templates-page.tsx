import { useRef, useState, type SubmitEvent } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, LockKeyhole, Mail } from "lucide-react";
import { Link, useOutletContext } from "react-router";
import { APIError, submitOperation, type AdminOperationInput, type AdminSession } from "../api/client";
import { getOrderEmailTemplates, orderEmailDraftError, orderEmailTarget, publishOrderEmailAction } from "../api/order-email-templates";
import { Badge } from "../components/badge";
import { Button } from "../components/button";
import { allows } from "../components/governed-form";
import { OrderEmailPreview } from "../components/order-email-preview";
import { StatePanel } from "../components/state-panel";
import { indiaDateTime } from "../india";

export function OrderEmailTemplatesPage() {
  const session = useOutletContext<AdminSession>();
  if (session.selected_country !== "IN" || !session.navigation.some((item) => item.path === "/support/email-templates")) {
    return <StatePanel icon={LockKeyhole} title="Email template access unavailable" message="This workspace requires India Communications access." />;
  }
  const scope = [session.subject_id, session.selected_country, session.policy_revision, session.global_policy_revision].join(":");
  return <OrderEmailWorkspace key={scope} session={session} scope={scope} />;
}

function OrderEmailWorkspace({session, scope}: {session: AdminSession; scope: string}) {
  const client = useQueryClient();
  const [pages, setPages] = useState<(number | undefined)[]>([undefined]);
  const [subject, setSubject] = useState("");
  const [body, setBody] = useState("");
  const [reason, setReason] = useState("");
  const [validation, setValidation] = useState("");
  const attempt = useRef<{fingerprint: string; correlation: string} | undefined>(undefined);
  const cursor = pages.at(-1);
  const query = useQuery({
    queryKey: ["admin", "order-email-templates", scope, cursor],
    queryFn: ({signal}) => getOrderEmailTemplates(cursor, signal),
    gcTime: 0,
    retry: (count, error) => !(error instanceof APIError && error.status < 500) && count < 2,
  });
  const canPublish = session.capabilities.includes("admin.support.manage") && allows(session, "COMMUNICATIONS", "PUBLISH");
  const fresh = session.assurance.fresh_auth && session.assurance.mfa_satisfied;
  const mutation = useMutation({
    mutationFn: ({input, correlation}: {input: AdminOperationInput; correlation: string}) => submitOperation(input, session.csrf_token, correlation),
    onSuccess: () => { void client.invalidateQueries({queryKey: ["admin", "operations"]}); },
  });

  function submit(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!canPublish || !fresh || !query.data || mutation.isPending) return;
    const invalid = orderEmailDraftError(subject, body);
    if (invalid) {
      setValidation(invalid);
      return;
    }
    const input: AdminOperationInput = {domain: "SUPPORT", action: publishOrderEmailAction, target_id: orderEmailTarget,
      reason: reason.trim(), payload: {subject, body, expected_active_version: query.data.active_version}};
    if (input.reason.length < 8) {
      setValidation("Enter an approval reason of at least eight characters.");
      return;
    }
    setValidation("");
    const fingerprint = JSON.stringify(input);
    if (attempt.current?.fingerprint !== fingerprint) {
      attempt.current = {fingerprint, correlation: `admin-web-${crypto.randomUUID()}`};
    }
    mutation.mutate({input, correlation: attempt.current.correlation});
  }

  return <div className="page-stack management-workspace order-email-workspace">
    <header className="page-header">
      <div><h1>Order email templates</h1><p className="page-intro">Manage the English confirmation sent for new India orders.</p></div>
      <Button variant="secondary" onClick={() => { void query.refetch(); }}>Refresh templates</Button>
    </header>
    {query.isPending ? <p role="status">Loading order email templates…</p>
      : query.isError ? <StatePanel icon={AlertTriangle} tone="danger" title="Template history unavailable"
        message="The current approved version could not be verified." actionLabel="Try again" onAction={() => { void query.refetch(); }} />
      : <>
        <section className="panel" aria-labelledby="order-template-history">
          <h2 id="order-template-history">Published versions</h2>
          {query.data.items.length === 0 ? <StatePanel icon={Mail} title="No template approved in Admin"
            message="Submit a first template for review. A deployment-configured template can continue to apply until approval." />
            : query.data.items.map((item) => <details key={item.version} className="approval-actions order-email-version">
              <summary>Version {item.version} · {indiaDateTime.format(new Date(item.published_at))} {item.version === query.data.active_version ? <Badge tone="success">Active</Badge> : null}</summary>
              <div><OrderEmailPreview subject={item.subject} body={item.body} />
                {canPublish ? <Button variant="secondary" type="button" onClick={() => {
                  setSubject(item.subject); setBody(item.body); setValidation(""); mutation.reset();
                }}>Use as draft</Button> : null}
              </div>
            </details>)}
          {pages.length > 1 || query.data.next_before ? <div className="pagination">
            <Button variant="secondary" disabled={pages.length <= 1} onClick={() => { setPages(pages.slice(0, -1)); }}>Newer versions</Button>
            <Button variant="secondary" disabled={!query.data.next_before} onClick={() => { setPages([...pages, query.data.next_before]); }}>Older versions</Button>
          </div> : null}
        </section>
        {canPublish ? <section className="panel" aria-labelledby="order-template-draft">
          <h2 id="order-template-draft">Prepare a template</h2>
          <p>Insert <code>{"{{order_id}}"}</code> to show the customer’s order reference.</p>
          {!fresh ? <Link to="/login?reauth=mfa">Refresh MFA to request a change</Link> : null}
          <form className="franchise-form order-email-form" onSubmit={submit}>
            <label>Subject<input required value={subject} maxLength={240} onChange={(event) => {
              setSubject(event.target.value); setValidation(""); mutation.reset();
            }} /></label>
            <label>Message<textarea required rows={6} value={body} maxLength={8000} onChange={(event) => {
              setBody(event.target.value); setValidation(""); mutation.reset();
            }} /></label>
            <label>Approval reason<textarea required value={reason} minLength={8} maxLength={500}
              onChange={(event) => { setReason(event.target.value); setValidation(""); mutation.reset(); }} /></label>
            <div className="order-email-sample" aria-label="Template preview">
              <h3>Preview with a sample order</h3><OrderEmailPreview subject={subject} body={body} />
            </div>
            {validation || mutation.isError ? <p role="alert">{validation || mutation.error?.message}</p> : null}
            <Button type="submit" disabled={!fresh || query.isFetching || mutation.isPending || mutation.isSuccess}>{mutation.isPending ? "Submitting…" : "Request independent approval"}</Button>
            {mutation.isSuccess ? <p role="status">Submitted for independent approval. <Link to="/operations">Open Operations</Link></p> : null}
          </form>
        </section> : null}
      </>}
  </div>;
}
