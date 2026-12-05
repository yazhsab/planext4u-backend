import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";

import { App } from "./app";
import { adminSession, auditPage, cmsPageDraftPage, cmsWorkspaceDraft, governanceView, operationPage, problem, reportDetail, reportExport, reportPage, supportTicketPage } from "./test/fixtures";

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("administrator application", () => {
  it("renders the server-authorized workspace and security context", async () => {
    stubFetch(() => Response.json(adminSession));
    renderApp("/");

    expect(await screen.findByRole("heading", {name: "Administration overview"})).toBeVisible();
    expect(screen.getByRole("link", {name: "Audit trail"})).toBeVisible();
    expect(screen.getByText("Multi-factor security")).toBeVisible();
    expect(screen.getAllByText("Country Admin")).toHaveLength(2);
  });

  it("does not fetch or link audit events for a support-only role", async () => {
    const fetchMock = vi.fn(() => Promise.resolve(Response.json({
      ...adminSession,
      roles: ["SUPPORT_ADMIN"],
      capabilities: ["admin.shell.read", "admin.support.manage"],
      navigation: [{id: "workspace", label: "Workspace", path: "/", capability: "admin.shell.read"}],
    })));
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/audit");

    expect(await screen.findByRole("heading", {name: "Audit access unavailable"})).toBeVisible();
    expect(screen.queryByRole("link", {name: "Audit trail"})).not.toBeInTheDocument();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("loads tenant and country scoped audit data", async () => {
    stubFetch((input) => input.includes("/audit/events") ? Response.json(auditPage) : Response.json(adminSession));
    renderApp("/audit");

    expect(await screen.findByText("admin.session.opened")).toBeVisible();
    expect(screen.getByText("corr-synthetic-admin-001")).toBeVisible();
    expect(screen.getByText("Succeeded")).toBeVisible();
  });

  it("renders country-scoped privileged changes and independent approval controls", async () => {
    stubFetch((input) => input.endsWith("/operations") ? Response.json(operationPage) : Response.json(adminSession));
    renderApp("/operations");

    expect(await screen.findByRole("heading", {name: "Privileged operations"})).toBeVisible();
    expect(await screen.findByText("customer-synthetic-001")).toBeVisible();
    expect(screen.getByText("Pending Approval")).toBeVisible();
    expect(screen.getByText("Review")).toBeVisible();
  });

  it("renders the masked country governance workspace", async () => {
    stubFetch((input) => input.endsWith("/governance") ? Response.json(governanceView) : Response.json(adminSession));
    renderApp("/governance");

    expect(await screen.findByRole("heading", {name: "Governance & intelligence"})).toBeVisible();
    expect(screen.getByText("policy-IN-2026.08")).toBeVisible();
    expect(screen.getByText("Emergency within SLA")).toBeVisible();
    expect(screen.getAllByText(/PII masked/)).not.toHaveLength(0);
  });

  it("renders country-scoped reports and submits an authorized audited export", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const path = requestURL(input);
      if (path.endsWith("/governance")) return Promise.resolve(Response.json(governanceView));
      if (path.includes("/reports?") && init?.method !== "POST") return Promise.resolve(Response.json(reportPage));
      if (path.endsWith("/reports/social-active/exports") && init?.method === "POST") {
        expect(new Headers(init.headers).get("X-CSRF-Token")).toBe(adminSession.csrf_token);
        expect(new Headers(init.headers).get("X-Correlation-ID")).toMatch(/^admin-report-/);
        expect(init.body).toContain('"format":"CSV"');
        return Promise.resolve(Response.json(reportExport, {status: 202}));
      }
      return Promise.resolve(Response.json(adminSession));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/reports");

    expect(await screen.findByRole("heading", {name: "Country reports"})).toBeVisible();
    expect(screen.getByText("Socio active")).toBeVisible();
    expect(screen.getAllByText("PII masked")).not.toHaveLength(0);
    await user.click(screen.getByRole("button", {name: "Request CSV export for Socio active"}));
    await user.type(screen.getByLabelText("Verified export reason"), "Quarterly operations reconciliation");
    await user.click(screen.getByRole("button", {name: "Submit request"}));

    expect(await screen.findByRole("link", {name: "Download CSV"})).toHaveAttribute("href", reportExport.download_url);
  });

  it("keeps report reads available while denying export without server authorization", async () => {
    const restricted = {...adminSession, capabilities: adminSession.capabilities.filter((capability) => capability !== "admin.reporting.export")};
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const path = requestURL(input);
      return Promise.resolve(Response.json(path.endsWith("/governance") ? governanceView : path.includes("/reports?") ? reportPage : restricted));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/reports");

    expect(await screen.findByRole("heading", {name: "Country reports"})).toBeVisible();
    expect(screen.getAllByText("Export not authorized")).toHaveLength(governanceView.metrics.length);
    expect(screen.queryByRole("button", {name: /Request CSV export/})).not.toBeInTheDocument();
  });

  it("requires fresh authentication before requesting a report export", async () => {
    const staleSession = {...adminSession, assurance: {...adminSession.assurance, fresh_auth: false}};
    stubFetch((input) => input.endsWith("/governance") ? Response.json(governanceView) : input.includes("/reports?") ? Response.json(reportPage) : Response.json(staleSession));
    renderApp("/reports");

    const exportButtons = await screen.findAllByRole("button", {name: /Request CSV export/});
    expect(exportButtons[0]).toBeDisabled();
    expect(screen.getAllByRole("link", {name: "Re-authenticate to export"})[0]).toHaveAttribute("href", "/login?reauth=mfa");
  });

  it("does not request reports without the governance read capability", async () => {
    const restricted = {...adminSession, capabilities: ["admin.shell.read"]};
    const fetchMock = vi.fn(() => Promise.resolve(Response.json(restricted)));
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/reports");

    expect(await screen.findByRole("heading", {name: "Reports access unavailable"})).toBeVisible();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("renders explicit empty and contract failure states for reports", async () => {
    stubFetch((input) => input.endsWith("/governance") ? Response.json({...governanceView, metrics: []}) : input.includes("/reports?") ? Response.json({items: []}) : Response.json(adminSession));
    const emptyView = renderApp("/reports");
    expect(await screen.findByRole("heading", {name: "No published report metrics"})).toBeVisible();
    emptyView.unmount();
    vi.unstubAllGlobals();

    stubFetch((input) => input.endsWith("/governance") ? problem(403, "ADMIN_GOVERNANCE_FORBIDDEN", "Reports are unavailable.") : input.includes("/reports?") ? Response.json(reportPage) : Response.json(adminSession));
    renderApp("/reports");
    expect(await screen.findByRole("heading", {name: "Reports could not be loaded"})).toBeVisible();
    expect(screen.getByText(/Reference: corr-synthetic-problem/)).toBeVisible();
  });

  it("surfaces export failures and permits a safe retry", async () => {
    const user = userEvent.setup();
    let rejectExport = true;
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const path = requestURL(input);
      if (path.endsWith("/governance")) return Promise.resolve(Response.json(governanceView));
      if (path.includes("/reports?") && init?.method !== "POST") return Promise.resolve(Response.json(reportPage));
      if (path.endsWith("/reports/social-active/exports") && init?.method === "POST") {
        if (rejectExport) return Promise.resolve(problem(403, "ADMIN_OPERATION_FORBIDDEN", "Export is not available."));
        return Promise.resolve(Response.json(reportExport, {status: 202}));
      }
      return Promise.resolve(Response.json(adminSession));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/reports");

    await screen.findByRole("heading", {name: "Country reports"});
    await user.click(screen.getByRole("button", {name: "Request CSV export for Socio active"}));
    await user.type(screen.getByLabelText("Verified export reason"), "Verified reporting request");
    await user.click(screen.getByRole("button", {name: "Submit request"}));
    expect(await screen.findByText(/Export is not available.*corr-synthetic-problem/)).toBeVisible();

    rejectExport = false;
    await user.click(screen.getByRole("button", {name: "Submit request"}));
    expect(await screen.findByRole("link", {name: "Download CSV"})).toBeVisible();
  });

  it("renders lineage and applies report detail date filters", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn((input: RequestInfo | URL) => Promise.resolve(Response.json(requestURL(input).includes("/reports/social-active?") ? reportDetail : adminSession)));
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/reports/social-active");

    expect(await screen.findByRole("heading", {name: "Socio active"})).toBeVisible();
    expect(screen.getByText("governance.report_cards")).toBeVisible();
    await user.type(screen.getByLabelText("From"), "2026-08-01");
    await user.type(screen.getByLabelText("To"), "2026-08-31");
    await user.click(screen.getByRole("button", {name: "Apply filters"}));
    await waitFor(() => { expect(fetchMock.mock.calls.some(([input]) => requestURL(input).includes("from=2026-08-01"))).toBe(true); });
  });

  it("previews order confirmation text and reuses the exact draft request after a failure", async () => {
    const submissions: {correlation: string | null; payload: string | null}[] = [];
    vi.stubGlobal("fetch", vi.fn((input: string, init?: RequestInit) => {
      if (input.includes("/support/order-email-templates")) return Promise.resolve(Response.json({active_version: 0, items: []}));
      if (input.endsWith("/operations") && init?.method === "POST") {
        const payload = typeof init.body === "string" ? init.body : null;
        submissions.push({correlation: new Headers(init.headers).get("X-Correlation-ID"), payload});
        if (submissions.length === 1) return Promise.resolve(problem(503, "TEMPORARY", "Try again shortly."));
        return Promise.resolve(Response.json({...operationPage.changes[0], status: "PENDING_APPROVAL"}));
      }
      return Promise.resolve(Response.json({...adminSession, selected_country: "IN",
        capabilities: [...adminSession.capabilities, "admin.support.manage"],
        navigation: [...adminSession.navigation, {id:"email-templates", label:"Email templates",
          path:"/support/email-templates", capability:"admin.support.manage"}]}));
    }));
    renderApp("/support/email-templates");
    const user = userEvent.setup();
    expect(await screen.findByRole("heading", {name: "No template approved in Admin"})).toBeVisible();
    await user.type(screen.getByLabelText("Subject", {selector:"input"}), "Order confirmation");
    const message = screen.getByLabelText("Message", {selector:"textarea"});
    fireEvent.change(message, {target:{value:"Order {{order_id}} was placed."}});
    expect(screen.getByText("Order 00000000-0000-4000-8000-000000000001 was placed.")).toBeVisible();
    await user.type(screen.getByLabelText("Approval reason"), "Review the updated wording");
    const request = screen.getByRole("button", {name:"Request independent approval"});
    await user.click(request);
    expect(await screen.findByText("Try again shortly.")).toBeVisible();
    await user.click(request);
    expect(await screen.findByText("Submitted for independent approval.")).toBeVisible();
    expect(submissions).toHaveLength(2);
    expect(submissions[0]).toEqual(submissions[1]);
    expect(submissions[0]?.payload).toContain('"expected_active_version":0');
  });

  it("pages published templates and lets an eligible operator reuse a version as a draft", async () => {
    const requests: string[] = [];
    const version = (value: number) => ({
      version: value, subject: `Confirmation version ${String(value)}`, body: "Your order {{order_id}} is confirmed.",
      change_id: `change-${"b".repeat(64)}`, published_at: "2026-12-02T06:00:00Z",
    });
    stubFetch((path) => {
      if (path.includes("/support/order-email-templates")) {
        requests.push(path);
        return path.includes("?before=2")
          ? Response.json({active_version: 2, items: [version(1)]})
          : Response.json({active_version: 2, items: [version(2)], next_before: 2});
      }
      return Response.json({...adminSession, selected_country: "IN",
        capabilities: [...adminSession.capabilities, "admin.support.manage"],
        navigation: [...adminSession.navigation, {id:"email-templates", label:"Email templates",
          path:"/support/email-templates", capability:"admin.support.manage"}]});
    });
    renderApp("/support/email-templates");
    const user = userEvent.setup();

    expect(await screen.findByText("Active")).toBeVisible();
    await user.click(screen.getByRole("button", {name:"Older versions"}));
    await user.click(await screen.findByText(/^Version 1 ·/));
    await user.click(screen.getByRole("button", {name:"Use as draft"}));
    expect(screen.getByLabelText("Subject", {selector:"input"})).toHaveValue("Confirmation version 1");

    await user.click(screen.getByRole("button", {name:"Newer versions"}));
    expect(await screen.findByText("Active")).toBeVisible();
    await user.click(screen.getByRole("button", {name:"Refresh templates"}));
    await waitFor(() => { expect(requests).toHaveLength(4); });
    expect(requests[1]).toMatch(/\?before=2$/);
    expect(screen.getByLabelText("Subject", {selector:"input"})).toHaveValue("Confirmation version 1");
  });

  it("schedules a scoped broadcast with the precise generation and retries the same proposal", async () => {
    const audienceID = "d1c43e1a-7624-492f-b95b-c5fed85ddae5";
    const pageBefore = "a26eee1d-09e5-4d0f-8b19-4a308f41fda1";
    const sent: {body: string; correlation: string | null}[] = [];
    vi.stubGlobal("fetch", vi.fn((input: string, init?: RequestInit) => {
      if (input.includes("/support/broadcast-audiences")) {
        return Promise.resolve(Response.json(input.includes("?before=")
          ? {items: [{id: audienceID, name: "India beta audience", revision: 2, membership_revision: 21}]}
          : {items: [], next_before: pageBefore}));
      }
      if (input.includes("/support/broadcasts")) return Promise.resolve(Response.json({items: []}));
      if (input.endsWith("/operations") && init?.method === "POST") {
        sent.push({body: typeof init.body === "string" ? init.body : "", correlation: new Headers(init.headers).get("X-Correlation-ID")});
        return Promise.resolve(sent.length === 1 ? problem(503, "TEMPORARY", "Try again shortly.") : Response.json(operationPage.changes[0]));
      }
      return Promise.resolve(Response.json({...adminSession, navigation: [...adminSession.navigation,
        {id: "broadcasts", label: "Broadcasts", path: "/support/broadcasts", capability: "admin.support.manage"}]}));
    }));
    renderApp("/support/broadcasts");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", {name: "More audiences"}));
    expect(await screen.findByRole("option", {name: "India beta audience · generation 21"})).toBeVisible();
    await user.click(screen.getByRole("button", {name: "Previous audiences"}));
    expect(await screen.findByText("No active, computed audiences are available.")).toBeVisible();
    await user.click(screen.getByRole("button", {name: "More audiences"}));
    await screen.findByRole("option", {name: "India beta audience · generation 21"});
    await user.selectOptions(screen.getByLabelText("Audience", {selector: "select"}), audienceID);
    await user.type(screen.getByLabelText("Push title"), "Local update");
    fireEvent.change(screen.getByLabelText("Push message"), {target: {value: "Visit our shop."}});
    fireEvent.change(screen.getByLabelText("Schedule in India time, optional"), {target: {value: "2026-12-03T14:45"}});
    await user.type(screen.getByLabelText("Approval reason"), "Review this holiday push");
    expect(screen.getByLabelText("Push preview")).toHaveTextContent("Visit our shop.");
    await user.click(screen.getByRole("button", {name: "Request independent approval"}));
    expect(await screen.findByRole("alert")).toHaveTextContent("Try again shortly.");
    await user.click(screen.getByRole("button", {name: "Request independent approval"}));
    expect(await screen.findByRole("link", {name: "Open Operations"})).toBeVisible();
    expect(sent[0]).toEqual(sent[1]);
    expect(sent[0]?.body).toContain('"membership_revision":21');
    expect(sent[0]?.body).toContain('"scheduled_at":"2026-12-03T09:15:00Z"');
  });

  it("shows delivery outcomes and lets a publisher request cancellation", async () => {
    const id = "946bce5d-4cfe-43e4-bb87-a724b7930ca5";
    const calls: string[] = [];
    vi.stubGlobal("fetch", vi.fn((input: string, init?: RequestInit) => {
      if (input.includes("/support/broadcast-audiences")) return Promise.resolve(Response.json({items: []}));
      if (input.includes("/support/broadcasts")) {
        return Promise.resolve(Response.json({items: [{
          id, audience_id: id, audience_revision: 2, membership_revision: 4, member_count: 5,
          due_at: "2026-12-02T08:00:00Z", expires_at: "2100-01-01T08:00:00Z", created_at: "2026-12-02T08:00:00Z",
          cancelled: false, subject: "Pending update", body: "Delivery recap", targets: 5,
          pending: 2, accepted: 1, suppressed: 1, failed: 0, unknown: 1, stopped: 0,
        }]}));
      }
      if (input.endsWith("/operations") && init?.method === "POST") {
        if (typeof init.body === "string") calls.push(init.body);
        return Promise.resolve(Response.json(operationPage.changes[0]));
      }
      return Promise.resolve(Response.json({...adminSession, navigation: [...adminSession.navigation,
        {id: "broadcasts", label:"Broadcasts", path:"/support/broadcasts", capability:"admin.support.manage"}]}));
    }));
    renderApp("/support/broadcasts");
    const user = userEvent.setup();
    await user.click(await screen.findByText(/^Pending update ·/));
    expect(screen.getByText("Outcome unknown")).toBeVisible();
    await user.type(screen.getByLabelText("Cancellation reason"), "Prevent remaining pushes");
    await user.click(screen.getByRole("button", {name: "Request cancellation"}));
    expect(await screen.findByRole("link", {name: "Open Operations"})).toBeVisible();
    expect(calls[0]).toContain('"action":"CANCEL_SEGMENTED_PUSH"');
    expect(calls[0]).toContain(id);
  });

  it("loads scoped order email statuses and opens their signed receipts", async () => {
    const deliveryId = "bc3e5cf6-9ae2-4c2e-85ac-cf62f96eadc2";
    const orderId = "b738aacd-b00e-47dd-8fb3-720fba73fbd0";
    const stamp = "2026-12-02T06:00:00Z";
    const delivery = {id: deliveryId, status: "DELIVERED", needs_review: true, created_at: stamp, updated_at: stamp};
    const requests: string[] = [];
    stubFetch((path) => {
      if (path.includes("/support/email-deliveries")) requests.push(path);
      if (path.includes(`/support/email-deliveries/${deliveryId}`)) return Response.json({
        delivery, events: [{id: "msg_fixture", event_type: "email.failed", projected_status: "FAILED", disposition: "CONFLICT", occurred_at: stamp}],
      });
      if (path.includes("/support/email-deliveries")) return Response.json({items: [delivery]});
      return Response.json({...adminSession, selected_country: "IN", navigation: [...adminSession.navigation,
        {id: "email-deliveries", label: "Email delivery", path: "/support/email-deliveries", capability: "admin.support.manage"}]});
    });
    renderApp("/support/email-deliveries");
    const user = userEvent.setup();
    expect(await screen.findByText("Needs review")).toBeVisible();
    await user.type(screen.getByLabelText("Reference"), orderId);
    await user.click(screen.getByRole("button", {name: "Search"}));
    await waitFor(() => { expect(requests.some((path) => path.includes(`order_id=${orderId}`))).toBe(true); });
    await user.click(await screen.findByRole("button", {name: `View receipts for delivery ${deliveryId}`}));
    expect(await screen.findByText("Conflicting evidence")).toBeVisible();
  });

  it("keeps the email review route unavailable when the server omits access", async () => {
    const fetchMock = vi.fn(() => Promise.resolve(Response.json(adminSession)));
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/support/email-deliveries");
    expect(await screen.findByRole("heading", {name: "Email delivery access unavailable"})).toBeVisible();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("renders the country-scoped support queue without contact PII", async () => {
    stubFetch((input) => input.includes("/support/tickets") ? Response.json(supportTicketPage) : Response.json(adminSession));
    renderApp("/support");

    expect(await screen.findByRole("heading", {name: "Support queue"})).toBeVisible();
    expect(screen.getByText("Catalogue review needs assistance")).toBeVisible();
    expect(screen.getByText("vendor-synthetic-001")).toBeVisible();
    expect(screen.queryByText(/@/)).not.toBeInTheDocument();
  });

  it("filters and paginates the support queue through bounded query parameters", async () => {
    const user = userEvent.setup();
    const supportRequests: string[] = [];
    stubFetch((input) => {
      if (!input.includes("/support/tickets")) return Response.json(adminSession);
      supportRequests.push(input);
      return Response.json({...supportTicketPage, next_cursor: "support-cursor-2"});
    });
    renderApp("/support");

    await screen.findByText("Catalogue review needs assistance");
    await user.selectOptions(screen.getByLabelText("Owner role"), "VENDOR");
    await waitFor(() => { expect(supportRequests.some((request) => request.includes("owner_role=VENDOR"))).toBe(true); });
    await user.selectOptions(screen.getByLabelText("Status"), "WAITING_FOR_SUPPORT");
    await waitFor(() => { expect(supportRequests.some((request) => request.includes("status=WAITING_FOR_SUPPORT"))).toBe(true); });
    await user.click(screen.getByRole("button", {name: "Next page"}));
    await waitFor(() => { expect(supportRequests.some((request) => request.includes("cursor=support-cursor-2"))).toBe(true); });
  });

  it("does not request support data without the server capability", async () => {
    const restricted = {
      ...adminSession,
      capabilities: ["admin.shell.read"],
      navigation: [{id: "workspace", label: "Workspace", path: "/", capability: "admin.shell.read"}],
    };
    const fetchMock = vi.fn(() => Promise.resolve(Response.json(restricted)));
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/support");

    expect(await screen.findByRole("heading", {name: "Support access unavailable"})).toBeVisible();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("renders safe empty and failure states for the support queue", async () => {
    stubFetch((input) => input.includes("/support/tickets") ? Response.json({items: []}) : Response.json(adminSession));
    const first = renderApp("/support");
    expect(await screen.findByRole("heading", {name: "No matching support tickets"})).toBeVisible();
    first.unmount();
    vi.unstubAllGlobals();

    stubFetch((input) => input.includes("/support/tickets") ? problem(422, "ADMIN_SUPPORT_FILTER_INVALID", "Check the support filters and try again.") : Response.json(adminSession));
    renderApp("/support");
    expect(await screen.findByRole("heading", {name: "Support queue could not be loaded"})).toBeVisible();
    expect(screen.getByText(/corr-synthetic-problem/)).toBeVisible();
  });

  it("renders and saves the server-authorized CMS page builder", async () => {
    const user = userEvent.setup();
    const existingDraft = cmsPageDraftPage.items[0];
    if (!existingDraft) throw new Error("Expected a CMS page draft fixture");
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const path = requestURL(input);
      if (path.endsWith("/cms/pages/customer-home/draft")) {
        expect(init?.method).toBe("PUT");
        expect(new Headers(init?.headers).get("X-CSRF-Token")).toBe(adminSession.csrf_token);
        if (typeof init?.body !== "string") throw new Error("Expected a JSON request body");
        expect(init.body).toContain('"title_key":"Customer storefront"');
        return Promise.resolve(Response.json({...existingDraft, revision: 4, page: {...existingDraft.page, title_key: "Customer storefront"}}));
      }
      if (path.endsWith("/cms/pages")) return Promise.resolve(Response.json(cmsPageDraftPage));
      return Promise.resolve(Response.json(adminSession));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/cms");

    expect(await screen.findByRole("heading", {name: "CMS page builder"})).toBeVisible();
    const title = (await screen.findAllByLabelText("Title key"))[0];
    if (!title) throw new Error("Expected the page title input");
    await user.clear(title);
    await user.type(title, "Customer storefront");
    await user.click(screen.getByRole("button", {name: "Save draft"}));
    expect(await screen.findByText("Draft revision 4 saved.")).toBeVisible();
  });

  it("edits CMS workspace feature flags without bypassing draft publication", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const path = requestURL(input);
      if (path.endsWith("/cms/workspace")) return Promise.resolve(Response.json(cmsWorkspaceDraft));
      return Promise.resolve(Response.json(adminSession));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/cms");
    await screen.findByRole("heading", {name: "CMS page builder"});
    await user.click(screen.getByRole("tab", {name: "App workspace"}));
    expect(await screen.findByRole("heading", {name: "Global app workspace"})).toBeVisible();
    expect(screen.getByLabelText("Web minimum")).toHaveValue("1.0.0");
    expect(screen.getByLabelText("Web latest")).toHaveValue("1.2.0");
    expect(screen.getByText("services")).toBeVisible();
    const publish = screen.getByRole("button", {name: "Request publication"});
    expect(publish).toBeEnabled();
    await user.click(publish);
    expect(await screen.findByText(/publication reason of at least 8 characters/)).toBeVisible();
  });

  it("does not request CMS drafts without the server capability", async () => {
    const restricted = {
      ...adminSession,
      capabilities: ["admin.shell.read"],
      navigation: [{id: "workspace", label: "Workspace", path: "/" as const, capability: "admin.shell.read"}],
    };
    const fetchMock = vi.fn(() => Promise.resolve(Response.json(restricted)));
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/cms");

    expect(await screen.findByRole("heading", {name: "Page builder access unavailable"})).toBeVisible();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("shows disabled pages and requires fresh authentication before CMS publication", async () => {
    const disabledDrafts = {items: cmsPageDraftPage.items.map((draft) => ({...draft, page: {...draft.page, enabled: false}}))};
    const staleSession = {...adminSession, assurance: {...adminSession.assurance, fresh_auth: false}};
    stubFetch((input) => input.endsWith("/cms/pages") ? Response.json(disabledDrafts) : Response.json(staleSession));
    renderApp("/cms");

    expect(await screen.findByText("Disabled")).toBeVisible();
    expect(screen.getByRole("link", {name: "Re-authenticate before publishing"})).toHaveAttribute("href", "/login?reauth=mfa");
    expect(screen.getByRole("button", {name: "Request publication"})).toBeDisabled();
  });

  it("renders CMS empty and contract failure states", async () => {
    stubFetch((input) => input.endsWith("/cms/pages") ? Response.json({items: []}) : Response.json(adminSession));
    const emptyView = renderApp("/cms");
    expect(await screen.findByRole("heading", {name: "No page drafts"})).toBeVisible();
    emptyView.unmount();

    stubFetch((input) => input.endsWith("/cms/pages") ? problem(403, "ADMIN_CONFIG_FORBIDDEN", "CMS access denied.") : Response.json(adminSession));
    renderApp("/cms");
    expect(await screen.findByRole("heading", {name: "Page drafts could not be loaded"})).toBeVisible();
    expect(screen.getByText(/Reference: corr-synthetic-problem/)).toBeVisible();
  });

  it("validates page routes and block JSON before saving", async () => {
    const user = userEvent.setup();
    stubFetch((input) => input.endsWith("/cms/pages") ? Response.json(cmsPageDraftPage) : Response.json(adminSession));
    renderApp("/cms");
    const route = await screen.findByLabelText("Route");
    await user.clear(route);
    await user.type(route, "invalid-route");
    await user.click(screen.getByRole("button", {name: "Save draft"}));
    expect(await screen.findByText("The page route must start with /.")).toBeVisible();

    await user.clear(route);
    await user.type(route, "/app");
    const content = (screen.getAllByLabelText("Block content (JSON object)"))[0];
    if (!content) throw new Error("Expected a block content editor");
    fireEvent.change(content, {target: {value: "{"}});
    await user.click(screen.getByRole("button", {name: "Save draft"}));
    expect(await screen.findByText("Block 1 contains invalid JSON.")).toBeVisible();
  });

  it("reorders, adds, removes and publishes page blocks through controlled operations", async () => {
    const user = userEvent.setup();
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(true);
    const pending = {...operationPage.changes[0], command: {...operationPage.changes[0]?.command, domain: "CMS" as const, action: "PUBLISH", target_id: "customer-home"}};
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const path = requestURL(input);
      if (path.endsWith("/cms/pages")) return Promise.resolve(Response.json(cmsPageDraftPage));
      if (path.endsWith("/operations") && init?.method === "POST") return Promise.resolve(Response.json(pending, {status: 201}));
      return Promise.resolve(Response.json(adminSession));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/cms");
    await screen.findByRole("button", {name: "Add block"});
    await user.click(screen.getByRole("button", {name: "Move Welcome down"}));
    await user.click(screen.getByRole("button", {name: "Add block"}));
    expect(screen.getByText("New section")).toBeVisible();
    await user.click(screen.getByRole("button", {name: "Remove New section"}));

    const pageChoice = screen.getByRole("button", {name: /Customer home.*Revision 3/});
    await user.click(pageChoice);
    expect(confirmSpy).toHaveBeenCalled();

    const reason = screen.getByLabelText("Publication reason");
    await user.type(reason, "Publish verified storefront blocks");
    await user.click(screen.getByRole("button", {name: "Request publication"}));
    expect(await screen.findByText("Publication submitted for independent approval.")).toBeVisible();
  });

  it("surfaces revision conflicts without overwriting a newer page draft", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const path = requestURL(input);
      if (path.endsWith("/cms/pages/customer-home/draft") && init?.method === "PUT") return Promise.resolve(problem(409, "ADMIN_CMS_REVISION_CONFLICT", "Draft revision changed."));
      if (path.endsWith("/cms/pages")) return Promise.resolve(Response.json(cmsPageDraftPage));
      return Promise.resolve(Response.json(adminSession));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/cms");
    const route = await screen.findByLabelText("Route");
    await user.type(route, "/new");
    await user.click(screen.getByRole("button", {name: "Save draft"}));
    expect(await screen.findByText(/This draft changed on the server/)).toBeVisible();
  });

  it("saves and publishes workspace versions, flags, and home sections", async () => {
    const user = userEvent.setup();
    let currentWorkspace = cmsWorkspaceDraft;
    const executed = {...operationPage.changes[0], command: {...operationPage.changes[0]?.command, domain: "CMS" as const, action: "PUBLISH", target_id: "workspace"}, status: "EXECUTED" as const};
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const path = requestURL(input);
      if (path.endsWith("/cms/workspace/draft") && init?.method === "PUT") {
        if (typeof init.body !== "string") throw new Error("Expected a JSON workspace body");
        const parsed = JSON.parse(init.body) as {workspace: typeof cmsWorkspaceDraft.workspace};
        currentWorkspace = {...cmsWorkspaceDraft, revision: 5, workspace: parsed.workspace};
        return Promise.resolve(Response.json(currentWorkspace));
      }
      if (path.endsWith("/cms/workspace")) return Promise.resolve(Response.json(currentWorkspace));
      if (path.endsWith("/operations") && init?.method === "POST") return Promise.resolve(Response.json(executed, {status: 201}));
      return Promise.resolve(Response.json(adminSession));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/cms");
    await screen.findByRole("heading", {name: "CMS page builder"});
    await user.click(screen.getByRole("tab", {name: "App workspace"}));
    const latest = await screen.findByLabelText("Android latest");
    await user.clear(latest);
    await user.type(latest, "1.3.0");
    const servicesToggle = screen.getByText("services").closest("label")?.querySelector("input");
    if (!servicesToggle) throw new Error("Expected the services feature toggle");
    await user.click(servicesToggle);
    await user.type(screen.getByLabelText("New flag key"), "emergency");
    await user.click(screen.getByRole("button", {name: "Add flag"}));
    await user.click(screen.getByRole("button", {name: "Add section"}));
    await user.click(screen.getByRole("button", {name: "Move Home hero down"}));
    await user.click(screen.getByRole("button", {name: "Save draft"}));
    expect(await screen.findByText("Workspace revision 5 saved.")).toBeVisible();

    await user.type(screen.getByLabelText("Publication reason"), "Publish verified app workspace");
    await user.click(screen.getByRole("button", {name: "Request publication"}));
    expect(await screen.findByText("Workspace publication executed.")).toBeVisible();
  });

  it("does not request governance without its server capability", async () => {
    const restricted = {
      ...adminSession,
      capabilities: ["admin.shell.read"],
      navigation: [
        {
          id: "workspace",
          label: "Workspace",
          path: "/" as const,
          capability: "admin.shell.read",
        },
      ],
    };
    const fetchMock = vi.fn(() => Promise.resolve(Response.json(restricted)));
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/governance");

    expect(
      await screen.findByRole("heading", {
        name: "Governance access unavailable",
      }),
    ).toBeVisible();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("renders governance failures and disabled or restricted projections", async () => {
    stubFetch((input) =>
      input.endsWith("/governance")
        ? problem(403, "ADMIN_GOVERNANCE_FORBIDDEN", "Governance is unavailable.")
        : Response.json(adminSession),
    );
    const failureView = renderApp("/governance");
    expect(
      await screen.findByRole("heading", { name: "Governance could not be loaded" }),
    ).toBeVisible();
    expect(screen.getByText(/Reference: corr-synthetic-problem/)).toBeVisible();
    failureView.unmount();

    stubFetch((input) =>
      input.endsWith("/governance")
        ? Response.json({
            ...governanceView,
            metrics: [
              {
                ...governanceView.metrics[0],
                unit: "count",
                masked: false,
              },
            ],
            feature_flags: { emergency: false },
          })
        : Response.json(adminSession),
    );
    renderApp("/governance");
    expect(await screen.findByText("Restricted", { exact: false })).toBeVisible();
    expect(screen.getByText("Disabled")).toBeVisible();
  });

  it("submits a controlled operation with CSRF and correlation evidence", async () => {
    const user = userEvent.setup();
    const executed = {...operationPage.changes[0], command: {...operationPage.changes[0]?.command, domain: "CATALOG" as const, action: "UPSERT", target_id: "item-synthetic-002"}, risk: "STANDARD" as const, status: "EXECUTED" as const};
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const path = requestURL(input);
      if (path.endsWith("/operations") && init?.method === "POST") {
        expect(new Headers(init.headers).get("X-CSRF-Token")).toBe(adminSession.csrf_token);
        expect(new Headers(init.headers).get("X-Correlation-ID")).toMatch(/^admin-web-/);
        expect(init.body).toContain("item-synthetic-002");
        return Promise.resolve(Response.json(executed, {status: 201}));
      }
      if (path.endsWith("/operations")) return Promise.resolve(Response.json(operationPage));
      return Promise.resolve(Response.json(adminSession));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/operations");
    await screen.findByText("customer-synthetic-001");

    await user.type(screen.getByLabelText("Target identifier"), "item-synthetic-002");
    await user.type(screen.getByLabelText("Verified reason"), "Publish verified catalogue information");
    await user.click(screen.getByRole("button", {name: "Submit controlled change"}));

    expect(await screen.findByText("Change executed.")).toBeVisible();
  });

  it("does not request operations without the server navigation capability", async () => {
    const restrictedSession = {...adminSession, capabilities: ["admin.shell.read"], navigation: [{id: "workspace", label: "Workspace", path: "/" as const, capability: "admin.shell.read"}]};
    const fetchMock = vi.fn(() => Promise.resolve(Response.json(restrictedSession)));
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/operations");

    expect(await screen.findByRole("heading", {name: "Operations access unavailable"})).toBeVisible();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("renders an explicit state when no operational domain is assigned", async () => {
    const restrictedSession = {...adminSession, capabilities: ["admin.shell.read", "admin.operations.read"]};
    stubFetch(() => Response.json(restrictedSession));
    renderApp("/operations");

    expect(await screen.findByRole("heading", {name: "No operational domain assigned"})).toBeVisible();
  });

  it("renders empty and permission failure operation states", async () => {
    stubFetch((input) => input.endsWith("/operations") ? Response.json({changes: []}) : Response.json(adminSession));
    const view = renderApp("/operations");
    expect(await screen.findByRole("heading", {name: "No changes in this country"})).toBeVisible();
    view.unmount();

    stubFetch((input) => input.endsWith("/operations") ? problem(403, "ADMIN_OPERATION_FORBIDDEN", "Operations are not available for this role.") : Response.json(adminSession));
    renderApp("/operations");
    expect(await screen.findByRole("heading", {name: "Operations could not be loaded"})).toBeVisible();
    expect(screen.getByText(/Reference: corr-synthetic-problem/)).toBeVisible();
  });

  it("validates operation identifiers, reasons, and sensitive payloads before submit", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn((input: RequestInfo | URL) => Promise.resolve(Response.json(requestURL(input).endsWith("/operations") ? operationPage : adminSession)));
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/operations");
    await screen.findByText("customer-synthetic-001");
    const initialCalls = fetchMock.mock.calls.length;

    await user.type(screen.getByLabelText("Target identifier"), "invalid target");
    await user.type(screen.getByLabelText("Verified reason"), "short");
    fireEvent.change(screen.getByLabelText("Operation payload (JSON object)"), {target: {value: `{"provider_secret":"unsafe"}`}});
    await user.click(screen.getByRole("button", {name: "Submit controlled change"}));

    expect(await screen.findByText(/Use letters, numbers/)).toBeVisible();
    expect(screen.getByText(/at least 8 characters/)).toBeVisible();
    expect(screen.getByText(/without password, token, or secret fields/)).toBeVisible();
    expect(fetchMock).toHaveBeenCalledTimes(initialCalls);
  });

  it("shows exact advertising evidence to an independent reviewer without exposing the binding fingerprint", async () => {
    const user = userEvent.setup();
    const fingerprint = "a".repeat(64);
    const change = operationPage.changes[0];
    if (!change) throw new Error("Missing operation test fixture.");
    const cashPage = {changes: [{...change, command: {...change.command, domain: "POLICY", action: "RECONCILE_AD_CASH_RECEIPT",
      target_id: "advertising-cash-receipt", reason: "Verify finalized remittance against the bank credit",
      payload: {remittance_reference: "admob:remittance-001", bank_movement_reference: "bank:credit-001", binding_sha256: fingerprint},
    }}]};
    stubFetch((input) => input.endsWith("/operations") ? Response.json(cashPage) : Response.json(adminSession));
    renderApp("/operations");
    await user.click(await screen.findByText("Review", {selector: "summary"}));
    expect(screen.getByText("admob:remittance-001")).toBeVisible();
    expect(screen.getByText("bank:credit-001")).toBeVisible();
    expect(screen.getByText(/Verify finalized remittance/)).toBeVisible();
    expect(screen.queryByText(fingerprint)).not.toBeInTheDocument();
    expect(screen.getByRole("button", {name: "Approve"})).toBeEnabled();
  });

  it("requires another administrator and supports approve or reject decisions", async () => {
    const user = userEvent.setup();
    const selfPage = {changes: [{...operationPage.changes[0], requested_by: adminSession.subject_id}]};
    stubFetch((input) => input.endsWith("/operations") ? Response.json(selfPage) : Response.json(adminSession));
    const view = renderApp("/operations");
    expect(await screen.findByText("Awaiting another administrator")).toBeVisible();
    view.unmount();

    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const path = requestURL(input);
      if (path.endsWith("/approve")) return Promise.resolve(Response.json({...operationPage.changes[0], status: "EXECUTED", approved_by: adminSession.subject_id, revision: 2}));
      if (path.endsWith("/reject")) return Promise.resolve(Response.json({...operationPage.changes[0], status: "REJECTED", approved_by: adminSession.subject_id, revision: 2}));
      if (path.endsWith("/operations")) return Promise.resolve(Response.json(operationPage));
      return Promise.resolve(Response.json(adminSession));
    });
    vi.stubGlobal("fetch", fetchMock);
    const approvalView = renderApp("/operations");
    await screen.findByText("customer-synthetic-001");
    await user.click(screen.getByText("Review"));
    await user.click(screen.getByRole("button", {name: "Approve"}));
    await waitFor(() => { expect(fetchMock.mock.calls.some(([input]) => requestURL(input).endsWith("/approve"))).toBe(true); });
    approvalView.unmount();

    vi.stubGlobal("fetch", fetchMock);
    renderApp("/operations");
    await screen.findByText("customer-synthetic-001");
    await user.click(screen.getByText("Review"));
    await user.type(screen.getByLabelText("Rejection reason"), "Independent review found invalid evidence");
    await user.click(screen.getByRole("button", {name: "Reject"}));
    await waitFor(() => { expect(fetchMock.mock.calls.some(([input]) => requestURL(input).endsWith("/reject"))).toBe(true); });
  });

  it("blocks privileged submission when fresh authentication has expired", async () => {
    stubFetch((input) => input.endsWith("/operations") ? Response.json(operationPage) : Response.json({...adminSession, assurance: {...adminSession.assurance, fresh_auth: false}}));
    renderApp("/operations");
    await screen.findByText("customer-synthetic-001");
    expect(screen.getByRole("button", {name: "Submit controlled change"})).toBeDisabled();
    expect(screen.getByRole("link", {name: "Re-authenticate before submitting"})).toHaveAttribute("href", "/login?reauth=mfa");
  });

  it("renders the audit empty state without inventing rows", async () => {
    stubFetch((input) => input.includes("/audit/events") ? Response.json({entries: [], has_more: false}) : Response.json(adminSession));
    renderApp("/audit");

    expect(await screen.findByRole("heading", {name: "No matching events"})).toBeVisible();
    expect(screen.queryByRole("table")).not.toBeInTheDocument();
  });

  it("uses the opaque server cursor for audit pagination", async () => {
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const path = requestURL(input);
      if (path.includes("/audit/events")) {
        return Promise.resolve(Response.json(path.includes("cursor-next") ? auditPage : {...auditPage, has_more: true, next_cursor: "cursor-next"}));
      }
      return Promise.resolve(Response.json(adminSession));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/audit");
    await screen.findByText("admin.session.opened");

    fireEvent.click(screen.getByRole("button", {name: "Next"}));
    await waitFor(() => { expect(fetchMock.mock.calls.some(([input]) => requestURL(input).includes("cursor=cursor-next"))).toBe(true); });
    expect(screen.getByText("Page 2")).toBeVisible();
		const previous = screen.getByRole("button", {name: "Previous"});
		await waitFor(() => { expect(previous).toBeEnabled(); });
		fireEvent.click(previous);
		await waitFor(() => { expect(screen.getByText("Page 1")).toBeVisible(); });
  });

  it("opens and closes the responsive navigation control", async () => {
    const user = userEvent.setup();
    stubFetch(() => Response.json(adminSession));
    renderApp("/");
    const open = await screen.findByRole("button", {name: "Open navigation"});
    await user.click(open);
		const close = screen.getAllByRole("button", {name: "Close navigation"})[0];
		if (!close) throw new Error("Close navigation control missing");
		expect(close).toHaveAttribute("aria-expanded", "true");
		await user.click(close);
    expect(screen.getByRole("button", {name: "Open navigation"})).toHaveAttribute("aria-expanded", "false");
  });

  it("shows the secure sign-in state for an expired session", async () => {
    stubFetch(() => problem(401, "ADMIN_AUTHENTICATION_REQUIRED", "Sign in with an administrator account."));
    renderApp("/");

    expect(await screen.findByRole("heading", {name: "Administrator sign-in required"})).toBeVisible();
    expect(screen.getByRole("link", {name: "Go to secure sign-in"})).toHaveAttribute("href", "/login");
  });

  it("shows the MFA recovery route when assurance is insufficient", async () => {
    stubFetch(() => problem(403, "ADMIN_MFA_REQUIRED", "Complete multi-factor authentication to continue."));
    renderApp("/");

    expect(await screen.findByRole("heading", {name: "Multi-factor verification required"})).toBeVisible();
    expect(screen.getByRole("link", {name: "Verify identity"})).toHaveAttribute("href", "/login?reauth=mfa");
  });

  it("starts sign-in from the public login route without requiring a session", () => {
    const fetch = vi.fn();
    vi.stubGlobal("fetch", fetch);
    renderApp("/login");

    expect(screen.getByRole("heading", {name: "Sign in to Planext4u Administration"})).toBeVisible();
    expect(screen.getByRole("link", {name: "Continue to identity provider"})).toHaveAttribute("href", "/admin/api/v1/auth/login");
    expect(fetch).not.toHaveBeenCalled();
  });

  it("offers retry after the provider rejects fresh multi-factor verification", () => {
    renderApp("/login?issue=mfa");

    expect(screen.getByRole("heading", {name: "Verify your identity"})).toBeVisible();
    expect(screen.getByText("Complete a fresh multi-factor verification with your identity provider.")).toBeVisible();
    expect(screen.getByRole("link", {name: "Continue to identity provider"})).toHaveAttribute("href", "/admin/api/v1/auth/login");
  });

  it("recovers when an unavailable session service succeeds on retry", async () => {
    let attempts = 0;
    stubFetch(() => {
      attempts += 1;
			return attempts === 1 ? problem(400, "ADMIN_RESPONSE_INVALID", "The service response is unavailable.") : Response.json(adminSession);
    });
    renderApp("/");
    expect(await screen.findByRole("heading", {name: "Administration service unavailable"})).toBeVisible();
    fireEvent.click(screen.getByRole("button", {name: "Try again"}));
    expect(await screen.findByRole("heading", {name: "Administration overview"})).toBeVisible();
  });

  it("changes country with the session CSRF token and refreshes context", async () => {
    let country = "IN";
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const path = requestURL(input);
      if (path.endsWith("/session/country")) {
        expect(init?.method).toBe("PUT");
        expect(new Headers(init?.headers).get("X-CSRF-Token")).toBe(adminSession.csrf_token);
        country = "SG";
        return Promise.resolve(new Response(null, {status: 204}));
      }
      return Promise.resolve(Response.json({...adminSession, selected_country: country}));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/");

    const selector = await screen.findByRole("combobox", {name: "Country context"});
    fireEvent.change(selector, {target: {value: "SG"}});
    await waitFor(() => expect(selector).toHaveValue("SG"));
  });

  it("validates audit filters before requesting the API", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn((input: RequestInfo | URL) => Promise.resolve(requestURL(input).includes("/audit/events") ? Response.json(auditPage) : Response.json(adminSession)));
    vi.stubGlobal("fetch", fetchMock);
    renderApp("/audit");
    await screen.findByText("admin.session.opened");
    const initialCalls = fetchMock.mock.calls.length;

    await user.type(screen.getByLabelText("Event action"), "INVALID ACTION");
    await user.click(screen.getByRole("button", {name: "Apply filter"}));
    expect(await screen.findByText(/Use a valid event action/)).toBeVisible();
    expect(fetchMock).toHaveBeenCalledTimes(initialCalls);
  });
});

function renderApp(initialEntry: string) {
  const queryClient = new QueryClient({defaultOptions: {queries: {retry: false, gcTime: 0}, mutations: {retry: false}}});
  return render(<QueryClientProvider client={queryClient}><MemoryRouter initialEntries={[initialEntry]}><App /></MemoryRouter></QueryClientProvider>);
}

function stubFetch(resolver: (input: string) => Response) {
  vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL) => Promise.resolve(resolver(requestURL(input)))));
}

function requestURL(input: RequestInfo | URL): string {
  if (typeof input === "string") return input;
  if (input instanceof URL) return input.href;
  return input.url;
}
