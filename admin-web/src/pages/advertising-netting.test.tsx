import {fireEvent, render, screen, waitFor, within} from "@testing-library/react";
import {QueryClient, QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter} from "react-router";
import {afterEach, describe, expect, it, vi} from "vitest";
import {type AdminOperationInput, type AdminSession} from "../api/client";
import {adminSession, operationPage} from "../test/fixtures";
import {AdvertisingCashReceipts} from "./advertising-cash-receipts";
import {App} from "../app";

const original = `change-${"a".repeat(64)}`, later = `change-${"b".repeat(64)}`;
const lineID = "c".repeat(64), olderID = "d".repeat(64);
const receipt = {id: later, change_id: later, provider: "ADMOB", currency: "INR", amount_minor: "70000",
  netted_in_amount_minor: "50000", gross_amount_minor: "120000", adjusted_amount_minor: "0", net_amount_minor: "120000",
  finalized_at: "2026-11-06T06:00:00Z", settled_at: "2026-11-06T07:00:00Z", recorded_at: "2026-11-06T08:00:00Z"};
const historyLine = {id: lineID, netting_change_id: later, original_change_id: original, currency: "INR", amount_minor: "50000",
  finalized_at: "2026-11-06T05:00:00Z", recorded_at: "2026-11-06T08:00:00Z"};

afterEach(() => {vi.restoreAllMocks(); vi.unstubAllGlobals();});

function start(options: {session?: AdminSession; disabled?: boolean; lose?: boolean; mismatch?: boolean; missingBinding?: boolean; historyOutage?: boolean} = {}) {
  const session = options.session ?? adminSession;
  const requests: {input: AdminOperationInput; body: string; correlation: string}[] = [], urls: string[] = [];
  let lose = options.lose ?? false, mismatch = options.mismatch ?? false;
  const fetcher = vi.fn((input: unknown, init?: RequestInit) => {
    const url = String(input); urls.push(url);
    if (init?.method === "POST") {
      const body = typeof init.body === "string" ? init.body : "", command = JSON.parse(body) as AdminOperationInput;
      const correlation = new Headers(init.headers).get("X-Correlation-ID") ?? "";
      requests.push({input: command, body, correlation});
      if (lose) {lose = false; return Promise.reject(new Error("Lost acknowledgement"));}
      const payload: Record<string, unknown> = {...command.payload, ...(options.missingBinding ? {} : {binding_sha256: "a".repeat(64)})};
      if (mismatch) {mismatch = false; payload.bank_movement_reference = "unrelated-credit";}
      return Promise.resolve(Response.json({...operationPage.changes[0], country: session.selected_country, requested_by: session.subject_id,
        command: {...command, correlation_id: correlation, payload}}));
    }
    if (url.includes("cash-netting-history")) {
      if (options.historyOutage) return Promise.resolve(new Response(null, {status: 503}));
      const query = new URL(url, "http://localhost").searchParams;
      if (query.get("direction") === "OUTGOING") return Promise.resolve(Response.json({items: []}));
      return Promise.resolve(Response.json(query.has("before_id") ? {items: [{...historyLine, id: olderID, amount_minor: "12345"}]} :
        {items: [historyLine], next_before_id: lineID}));
    }
    return Promise.resolve(Response.json({configured: !options.disabled, netting_configured: !options.disabled,
      netting_history_available: true, items: [receipt]}));
  });
  vi.stubGlobal("fetch", fetcher);
  render(<QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
    <MemoryRouter><AdvertisingCashReceipts session={session}/></MemoryRouter>
  </QueryClientProvider>);
  return {requests, urls, fetcher};
}

async function fill() {
  const form = await screen.findByRole("form", {name: "Request advertising cash netting"});
  for (const [label, value] of [["Netted publisher remittance reference", "publisher:net-001"],
    ["Settled bank credit reference", "bank:net-001"], ["Approval reason", "Review independently confirmed net deposit"]] as const) {
    fireEvent.change(within(form).getByLabelText(label), {target: {value}});
  }
  return form;
}

describe("India advertising netting", () => {
  it("requests only two evidence references and independently approved accounting", async () => {
    const {requests} = start();
    const form = await fill(); fireEvent.submit(form);
    expect(await within(form).findByRole("status")).toHaveTextContent("A different authorized administrator must approve it.");
    expect(requests).toHaveLength(1);
    expect(requests[0]?.input).toEqual({domain: "POLICY", action: "RECONCILE_AD_CASH_NETTING", target_id: "advertising-cash-receipt",
      reason: "Review independently confirmed net deposit", payload: {remittance_reference: "publisher:net-001", bank_movement_reference: "bank:net-001"}});
    expect(requests[0]?.body).not.toMatch(/amount_minor|deductions|currency|binding_sha256/);
    fireEvent.click(within(form).getByRole("button", {name: "Start another netting request"}));
    expect(within(form).getByLabelText("Netted publisher remittance reference")).toHaveValue("");
  });
  it.each([{lose: true}, {mismatch: true}])("recovers uncertain submissions with the exact original command", async options => {
    const {requests} = start(options);
    const form = await fill(); fireEvent.submit(form);
    await within(form).findByRole("alert");
    expect(within(form).getByLabelText("Settled bank credit reference")).toBeDisabled();
    expect(screen.getByRole("button", {name: "Refresh cash receipts"})).toBeDisabled();
    fireEvent.click(within(form).getByRole("button", {name: "Retry original netting request"}));
    await within(form).findByRole("status");
    expect(requests).toHaveLength(2); expect(requests[1]).toEqual(requests[0]);
    expect(screen.getByRole("button", {name: "Refresh cash receipts"})).toBeEnabled();
  });
  it("does not accept an acknowledgement without the current binding hash", async () => {
    start({missingBinding: true}); const form = await fill(); fireEvent.submit(form);
    expect(await within(form).findByRole("alert")).toHaveTextContent("could not be matched");
    expect(within(form).queryByRole("status")).not.toBeInTheDocument();
    expect(within(form).getByLabelText("Netted publisher remittance reference")).toBeDisabled();
  });
  it.each([
    {...adminSession, permissions: [{section: "PROGRAM_SETUP", action: "READ", allowed: true}]},
    {...adminSession, assurance: {...adminSession.assurance, mfa_satisfied: false}},
    {...adminSession, assurance: {...adminSession.assurance, fresh_auth: false}},
  ])("requires current publication authority and fresh MFA before submission", async session => {
    const {requests} = start({session});
    const form = await screen.findByRole("form", {name: "Request advertising cash netting"});
    expect(within(form).getByRole("button")).toBeDisabled(); fireEvent.submit(form); expect(requests).toHaveLength(0);
  });
  it("retains paginated, directional history while execution is disabled", async () => {
    const {urls} = start({disabled: true});
    fireEvent.click(await screen.findByRole("button", {name: "View netting history"}));
    const region = screen.getByRole("region", {name: "Netting history"});
    expect(await within(region).findByText("INR 500.00")).toBeVisible();
    expect(within(region).getByText(original)).toBeVisible();
    expect(within(region).getByText("06 Nov 2026, 10:30:00 IST")).toHaveAttribute("datetime", historyLine.finalized_at);
    fireEvent.click(within(region).getByRole("button", {name: "Older netting entries"}));
    expect(await within(region).findByText("INR 123.45")).toBeVisible();
    expect(urls.some(url => url.includes(`before_id=${lineID}`))).toBe(true);
    fireEvent.change(within(region).getByLabelText("History view"), {target: {value: "OUTGOING"}});
    expect(await within(region).findByText("No recorded corrections in this history view.")).toBeVisible();
    const outgoing = urls.filter(url => url.includes("direction=OUTGOING"));
    expect(outgoing).toHaveLength(1); expect(outgoing[0]).not.toContain("before_id");
    expect(screen.queryByRole("form", {name: "Request advertising cash netting"})).not.toBeInTheDocument();
  });
  it("keeps an unavailable history separate from an empty correction set", async () => {
    start({historyOutage: true}); fireEvent.click(await screen.findByRole("button", {name: "View netting history"}));
    const region = screen.getByRole("region", {name: "Netting history"});
    expect(await within(region).findByRole("alert")).toHaveTextContent("could not be verified");
    expect(within(region).queryByText("No recorded corrections in this history view.")).not.toBeInTheDocument();
  });
  it("does not fetch financial history without program read authority", () => {
    const {fetcher} = start({session: {...adminSession, permissions: [{section: "PROGRAM_SETUP", action: "PUBLISH", allowed: true}]}});
    expect(screen.getByText("Cash receipt access is restricted for this role.")).toBeVisible(); expect(fetcher).not.toHaveBeenCalled();
  });
});

function startApproval(options: {session?: AdminSession; self?: boolean; malformed?: boolean} = {}) {
  const session = options.session ?? adminSession, baseline = operationPage.changes[0], requests: unknown[] = [];
  if (!baseline) throw new Error("Missing operation fixture");
  let change = {...baseline, requested_by: options.self ? session.subject_id : "independent-requester", command: {...baseline.command,
    domain: "POLICY" as const, action: "RECONCILE_AD_CASH_NETTING", target_id: "advertising-cash-receipt",
    payload: {remittance_reference: "publisher:net-001", bank_movement_reference: "bank:net-001", binding_sha256: options.malformed ? "invalid" : "a".repeat(64)}}};
  vi.stubGlobal("fetch", vi.fn((input: unknown, init?: RequestInit) => {
    if (String(input).includes("/operations")) {
      if (init?.method === "POST") {requests.push(JSON.parse(typeof init.body === "string" ? init.body : "{}")); change = {...change, status: "EXECUTED", revision: 2}; return Promise.resolve(Response.json(change));}
      return Promise.resolve(Response.json({...operationPage, changes: [change]}));
    }
    return Promise.resolve(Response.json(session));
  }));
  render(<QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
    <MemoryRouter initialEntries={["/operations"]}><App/></MemoryRouter>
  </QueryClientProvider>);
  return requests;
}

describe("independent approval of netted deposits", () => {
  it("shows the exact references and submits a revision-bound decision", async () => {
    const requests = startApproval(); fireEvent.click(await screen.findByText("Review", {exact: true}));
    expect(screen.getByText("publisher:net-001")).toBeVisible(); expect(screen.getByText("bank:net-001")).toBeVisible();
    fireEvent.click(screen.getByRole("button", {name: "Approve"}));
    await waitFor(() => {expect(requests).toEqual([{expected_revision: 1}]);});
  });
  it("rejects malformed bound evidence", async () => {
    startApproval({malformed: true}); fireEvent.click(await screen.findByText("Review", {exact: true}));
    expect(screen.getByRole("alert")).toHaveTextContent("could not be verified"); expect(screen.getByRole("button", {name: "Approve"})).toBeDisabled();
  });
  it("keeps evidence and approval restricted to current program authority", async () => {
    startApproval({session: {...adminSession, permissions: [{section: "PROGRAM_SETUP", action: "READ", allowed: true}]}});
    fireEvent.click(await screen.findByText("Review", {exact: true})); expect(screen.queryByText("publisher:net-001")).not.toBeInTheDocument();
    expect(screen.getByRole("button", {name: "Approve"})).toBeDisabled();
  });
  it("requires a different administrator", async () => {
    startApproval({self: true}); expect(await screen.findByText("Awaiting another administrator")).toBeVisible();
    expect(screen.queryByRole("button", {name: "Approve"})).not.toBeInTheDocument();
  });
});
