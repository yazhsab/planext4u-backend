import { useState, type SubmitEvent } from "react";
import { useQuery } from "@tanstack/react-query";
import { AlertTriangle, LockKeyhole, Mail } from "lucide-react";
import { useOutletContext } from "react-router";

import { APIError, type AdminSession } from "../api/client";
import { emailDeliveryStatuses, getEmailDelivery, listEmailDeliveries, type EmailDelivery, type EmailDeliveryFilters, type EmailDeliveryStatus, type EmailReceipt } from "../api/email-deliveries";
import { Badge } from "../components/badge";
import { Button } from "../components/button";
import { StatePanel } from "../components/state-panel";
import "./email-deliveries-page.css";

const route = "/support/email-deliveries";
const statusLabels: Record<EmailDeliveryStatus, string> = {
  QUEUED: "Queued", SENDING: "Sending", SENT: "Accepted by provider", DELIVERED: "Delivered",
  FAILED: "Failed", SUPPRESSED: "Suppressed",
};
const eventLabels: Record<EmailReceipt["event_type"], string> = {
  "email.sent": "Accepted by provider", "email.delivered": "Delivered to mail server",
  "email.delivery_delayed": "Delivery delayed", "email.bounced": "Bounced",
  "email.complained": "Spam complaint", "email.failed": "Provider failed",
  "email.suppressed": "Provider suppressed",
};
const dispositionLabels: Record<EmailReceipt["disposition"], string> = {
  APPLIED: "Updated delivery", RECORDED: "Recorded", CONFLICT: "Conflicting evidence",
};
const reasonLabels: Record<NonNullable<EmailDelivery["reason"]>, string> = {
  VERIFIED_EMAIL_UNAVAILABLE: "Verified address unavailable",
  PREFERENCE_DISABLED: "Recipient opted out",
  CONSENT_NOT_GRANTED: "Consent unavailable",
  CONTACTABILITY_AUTHORITY_UNAVAILABLE: "Contactability check unavailable",
  DELIVERY_LEASE_EXPIRED: "Worker lease expired",
  INVALID_MESSAGE: "Invalid message",
  PROVIDER_AUTH_FAILED: "Provider authentication failed",
  PROVIDER_FAILED: "Provider failed",
  PROVIDER_INVALID_RESPONSE: "Provider response could not be confirmed",
  PROVIDER_NOT_CONFIGURED: "Provider unavailable",
  PROVIDER_REJECTED: "Provider rejected request",
  PROVIDER_RESULT_UNKNOWN: "Provider outcome unknown",
  RATE_LIMITED: "Provider rate limit",
  RESEND_BOUNCED: "Permanent bounce",
  RESEND_FAILED: "Signed failure",
  RESEND_SUPPRESSED: "Signed suppression",
  OTHER: "Other delivery condition",
};
const dateTime = new Intl.DateTimeFormat("en-IN", {dateStyle: "medium", timeStyle: "short", timeZone: "Asia/Kolkata"});
const statusTone = (status: EmailDeliveryStatus) => status === "DELIVERED" ? "success" : status === "FAILED" ? "danger" : "neutral";
const retry = (attempt: number, error: Error) => !(error instanceof APIError && error.status < 500) && attempt < 2;

export function EmailDeliveriesPage() {
  const session = useOutletContext<AdminSession>();
  const allowed = session.selected_country === "IN" && session.navigation.some((item) => item.path === route);
  if (!allowed) {
    return <StatePanel icon={LockKeyhole} title="Email delivery access unavailable" message="This workspace requires India Communications access." />;
  }
  const scope = [session.subject_id, session.selected_country, session.policy_revision, session.global_policy_revision].join(":");
  return <EmailDeliveryWorkspace key={scope} scope={scope} />;
}

function EmailDeliveryWorkspace({scope}: {scope: string}) {
  const [referenceType, setReferenceType] = useState<"order_id" | "delivery_id">("order_id");
  const [reference, setReference] = useState("");
  const [validation, setValidation] = useState("");
  const [filters, setFilters] = useState<EmailDeliveryFilters>({});
  const [pages, setPages] = useState<(string | undefined)[]>([undefined]);
  const [selected, setSelected] = useState<string>();
  const cursor = pages.at(-1);
  const query = useQuery({
    queryKey: ["admin", "email-deliveries", scope, filters, cursor],
    queryFn: ({signal}) => listEmailDeliveries(filters, cursor, signal),
    gcTime: 0,
    retry,
  });

  function search(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    const value = reference.trim().toLowerCase();
    if (value && (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(value))) {
      setValidation("Enter the full order or delivery ID.");
      return;
    }
    setValidation("");
    setFilters({status: filters.status, [referenceType]: value || undefined});
    setPages([undefined]);
    setSelected(undefined);
  }

  return <div className="page-stack">
    <header className="page-header">
      <div><h1>Order email delivery</h1><p className="page-intro">Review the current delivery status and signed provider events for India orders.</p></div>
      <Button variant="secondary" onClick={() => { void query.refetch(); }}>Refresh deliveries</Button>
    </header>
    <form className="filter-bar email-review-controls" onSubmit={search} aria-label="Search order emails">
      <div className="field-group">
        <label htmlFor="email-reference-type">Search by</label>
        <select id="email-reference-type" value={referenceType} onChange={(event) => { setReferenceType(event.target.value as typeof referenceType); }}>
          <option value="order_id">Order ID</option><option value="delivery_id">Delivery ID</option>
        </select>
      </div>
      <div className="field-group">
        <label htmlFor="email-reference">Reference</label>
        <input id="email-reference" value={reference} maxLength={36} autoComplete="off" spellCheck={false}
          aria-invalid={Boolean(validation)} aria-describedby={validation ? "email-reference-error" : undefined}
          onChange={(event) => { setReference(event.target.value); setValidation(""); }} />
        {validation ? <span id="email-reference-error" role="alert">{validation}</span> : null}
      </div>
      <div className="field-group">
        <label htmlFor="email-status">Delivery status</label>
        <select id="email-status" value={filters.status ?? ""} onChange={(event) => {
          setFilters({...filters, status: (event.target.value || undefined) as EmailDeliveryStatus | undefined});
          setPages([undefined]); setSelected(undefined);
        }}>
          <option value="">All statuses</option>
          {emailDeliveryStatuses.map((status) => <option key={status} value={status}>{statusLabels[status]}</option>)}
        </select>
      </div>
      <Button type="submit">Search</Button>
    </form>
    <section className="table-section" aria-labelledby="email-deliveries-heading">
      <div className="section-heading"><h2 id="email-deliveries-heading">Email deliveries</h2></div>
      {query.isPending ? <p role="status">Loading email deliveries…</p>
        : query.isError ? <DeliveryError title="Email deliveries could not be loaded" error={query.error} refresh={() => { void query.refetch(); }} />
        : query.data.items.length === 0 ? <StatePanel icon={Mail} title="No matching email deliveries" message="Check the reference or choose another delivery status." />
        : <div className="table-scroll" tabIndex={0}><table className="email-review-table" role="table">
          <thead role="rowgroup"><tr role="row"><th scope="col" role="columnheader">Delivery ID</th><th scope="col" role="columnheader">Status</th><th scope="col" role="columnheader">Reason</th><th scope="col" role="columnheader">Updated, IST</th><th scope="col" role="columnheader">Receipts</th></tr></thead>
          <tbody role="rowgroup">{query.data.items.map((item) => <tr role="row" key={item.id}>
            <td role="cell"><span className="email-review-cell-label" aria-hidden="true">Delivery ID</span><div><code>{item.id}</code></div></td>
            <td role="cell"><span className="email-review-cell-label" aria-hidden="true">Status</span><div><Badge tone={statusTone(item.status)}>{statusLabels[item.status]}</Badge>{item.needs_review ? <><br /><Badge tone="warning">Needs review</Badge></> : null}</div></td>
            <td role="cell"><span className="email-review-cell-label" aria-hidden="true">Reason</span><div>{item.reason ? reasonLabels[item.reason] : "—"}</div></td>
            <td role="cell"><span className="email-review-cell-label" aria-hidden="true">Updated, IST</span><div>{dateTime.format(new Date(item.updated_at))}</div></td>
            <td role="cell"><span className="email-review-cell-label" aria-hidden="true">Receipts</span><div><Button variant="quiet" aria-pressed={selected === item.id}
              aria-label={`View receipts for delivery ${item.id}`}
              onClick={() => { setSelected(item.id); }}>View receipts</Button></div></td>
          </tr>)}</tbody>
        </table></div>}
      {pages.length > 1 || query.data?.next_cursor ? <div className="pagination">
        <Button variant="secondary" disabled={pages.length <= 1} onClick={() => { setPages(pages.slice(0, -1)); setSelected(undefined); }}>Previous page</Button>
        <span>Page {pages.length}</span>
        <Button variant="secondary" disabled={!query.data?.next_cursor}
          onClick={() => { setPages([...pages, query.data?.next_cursor]); setSelected(undefined); }}>Next page</Button>
      </div> : null}
    </section>
    {selected && query.data?.items.some((item) => item.id === selected) ?
      <EmailReceiptHistory key={selected} scope={scope} deliveryID={selected} /> : null}
  </div>;
}

function EmailReceiptHistory({scope, deliveryID}: {scope: string; deliveryID: string}) {
  const [pages, setPages] = useState<(string | undefined)[]>([undefined]);
  const cursor = pages.at(-1);
  const query = useQuery({
    queryKey: ["admin", "email-receipts", scope, deliveryID, cursor],
    queryFn: ({signal}) => getEmailDelivery(deliveryID, cursor, signal),
    gcTime: 0,
    retry,
  });
  return <section className="table-section" aria-labelledby="email-receipt-heading">
    <div className="section-heading"><div><h2 id="email-receipt-heading">Signed receipt history</h2><code>{deliveryID}</code></div>
      <Button variant="secondary" onClick={() => { void query.refetch(); }}>Refresh receipts</Button>
    </div>
    {query.isPending ? <p role="status">Loading signed receipts…</p>
      : query.isError ? <DeliveryError title="Signed receipts could not be loaded" error={query.error} refresh={() => { void query.refetch(); }} />
      : <>
        <dl className="email-review-summary">
          <div><dt>Current status</dt><dd><Badge tone={statusTone(query.data.delivery.status)}>{statusLabels[query.data.delivery.status]}</Badge></dd></div>
          {query.data.delivery.resend_message_id ? <div><dt>Resend message ID</dt><dd><code>{query.data.delivery.resend_message_id}</code></dd></div> : null}
        </dl>
        {query.data.events.length === 0 ? <StatePanel icon={Mail} title="No signed receipts in this page" message="Check the current delivery status or refresh for newly received events." />
          : <div className="table-scroll" tabIndex={0}><table className="email-review-table" role="table">
            <thead role="rowgroup"><tr role="row"><th scope="col" role="columnheader">Event</th><th scope="col" role="columnheader">Receipt ID</th><th scope="col" role="columnheader">Result</th><th scope="col" role="columnheader">Occurred, IST</th></tr></thead>
            <tbody role="rowgroup">{query.data.events.map((event) => <tr role="row" key={event.id}>
              <td role="cell"><span className="email-review-cell-label" aria-hidden="true">Event</span><div>{eventLabels[event.event_type]}</div></td><td role="cell"><span className="email-review-cell-label" aria-hidden="true">Receipt ID</span><div><code>{event.id}</code></div></td>
              <td role="cell"><span className="email-review-cell-label" aria-hidden="true">Result</span><div><Badge tone={event.disposition === "CONFLICT" ? "warning" : "neutral"}>{dispositionLabels[event.disposition]}</Badge></div></td>
              <td role="cell"><span className="email-review-cell-label" aria-hidden="true">Occurred, IST</span><div>{dateTime.format(new Date(event.occurred_at))}</div></td>
            </tr>)}</tbody>
          </table></div>}
        {pages.length > 1 || query.data.next_cursor ? <div className="pagination">
          <Button variant="secondary" disabled={pages.length <= 1} onClick={() => { setPages(pages.slice(0, -1)); }}>Newer receipts</Button>
          <Button variant="secondary" disabled={!query.data.next_cursor} onClick={() => { setPages([...pages, query.data.next_cursor]); }}>Older receipts</Button>
        </div> : null}
      </>}
  </section>;
}

function DeliveryError({title, error, refresh}: {title: string; error: Error; refresh: () => void}) {
  return <StatePanel icon={AlertTriangle} tone="danger" title={title}
    message={error instanceof APIError ? error.message : "Check your connection and try again."}
    actionLabel="Try again" onAction={refresh} />;
}
