import {fireEvent, render, screen, waitFor, within} from "@testing-library/react";
import {QueryClient, QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter} from "react-router";
import {afterEach, describe, expect, it, vi} from "vitest";
import {type AdminOperationInput, type AdminSession} from "../api/client";
import {adminSession, operationPage} from "../test/fixtures";
import {AdvertisingSplitCredits} from "./advertising-split-credits";
import {App} from "../app";

const original = `change-${"a".repeat(64)}`, debit = `change-${"b".repeat(64)}`, older = `change-${"c".repeat(64)}`;
const credit = "d".repeat(64);
const settlement = {id: original, change_id: original, kind: "SPLIT_CREDIT_SETTLEMENT", provider: "ADMOB", currency: "INR", cash_amount_minor: "70000", gross_amount_minor: "120000", remaining_amount_minor: "110000", credit_count: 2, finalized_at: "2026-11-06T06:00:00Z", confirmed_at: "2026-11-06T07:00:00Z", recorded_at: "2026-11-06T08:00:00Z"};
const correction = {id: debit, change_id: debit, original_change_id: original, original_credit_id: credit, kind: "SPLIT_CREDIT_DEBIT", provider: "ADMOB", currency: "INR", amount_minor: "10000", finalized_at: "2026-11-06T09:00:00Z", settled_at: "2026-11-06T10:00:00Z", recorded_at: "2026-11-06T11:00:00Z"};
afterEach(() => {vi.restoreAllMocks(); vi.unstubAllGlobals();});

function start(options: {session?: AdminSession; disabled?: boolean; empty?: boolean; lose?: boolean; mismatch?: boolean; missingBinding?: boolean; wrongParent?: boolean; duplicate?: boolean; invalidAmount?: string; outage?: boolean; absent?: boolean; paged?: boolean} = {}) {
  const session = options.session ?? adminSession;
  let disabled = options.disabled ?? false, lose = options.lose ?? false, mismatch = options.mismatch ?? false;
  const requests: {input: AdminOperationInput; body: string; correlation: string}[] = [], urls: string[] = [];
  const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
  vi.stubGlobal("fetch", vi.fn((input: unknown, init?: RequestInit) => {
    const url = String(input); urls.push(url);
    if (init?.method === "POST") {
      const body = typeof init.body === "string" ? init.body : "", command = JSON.parse(body) as AdminOperationInput, correlation = new Headers(init.headers).get("X-Correlation-ID") ?? "";
      requests.push({input: command, body, correlation});
      if (lose) {lose = false; return Promise.reject(new Error("Lost response"));}
      const payload: Record<string, unknown> = {...command.payload, ...(options.missingBinding ? {} : {binding_sha256: "e".repeat(64)})};
      if (mismatch) {mismatch = false; payload.bank_debit_reference = "unrelated-debit";}
      return Promise.resolve(Response.json({...operationPage.changes[0], country: session.selected_country, requested_by: session.subject_id, command: {...command, correlation_id: correlation, payload}}));
    }
    if (url.includes("split-credit-debits")) {
      if (options.outage || options.absent) return Promise.resolve(new Response(null, {status: options.absent ? 404 : 503}));
      const row = {...correction, ...(options.wrongParent ? {original_change_id: older} : {}), ...(options.invalidAmount ? {amount_minor: options.invalidAmount} : {})};
      const after = new URL(url, "http://localhost").searchParams.has("before_change_id");
      return Promise.resolve(Response.json({configured: !disabled, items: options.empty ? [] : options.duplicate ? [row, row] : [after ? {...row, id: older, change_id: older, amount_minor: "1234"} : row], ...(options.paged && !after ? {next_before_change_id: debit} : {})}));
    }
    return Promise.resolve(Response.json({configured: false, items: [settlement]}));
  }));
  render(<QueryClientProvider client={client}><MemoryRouter><AdvertisingSplitCredits session={session}/></MemoryRouter></QueryClientProvider>);
  return {requests, urls, client, setDisabled: (value: boolean) => {disabled = value;}};
}
async function open() {fireEvent.click(await screen.findByRole("button", {name: "View physical debit corrections"}));}
async function fill() {
  const form = await screen.findByRole("form", {name: "Request split-credit advertising debit"});
  for (const [label, value] of [["Publisher adjustment reference", "publisher:correction-001"], ["Bank debit reference", "bank:physical-debit-001"], ["Approval reason", "Verify the independent physical debit against its actual credit"]]) fireEvent.change(within(form).getByLabelText(label ?? ""), {target: {value}});
  return form;
}

describe("India physical split-credit corrections", () => {
  it("keeps physical debits distinct from later recoveries and links the opaque actual credit", async () => {
    const {urls} = start({disabled: true}); await open();
    expect(await screen.findByText("INR 100.00")).toBeVisible();
    expect(screen.getByText(credit)).toBeVisible();
    expect(screen.getByText(/Recoveries through later settlements/)).toBeVisible();
    expect(screen.getByText(/15:30:00 IST/)).toBeVisible();
    expect(screen.queryByRole("form", {name: "Request split-credit advertising debit"})).not.toBeInTheDocument();
    expect(urls).toContain(`/admin/api/v1/advertising/split-credit-debits?original_change_id=${original}`);
  });
  it("supports a separate debit flag while incoming settlements are paused", async () => {
    const {requests} = start(); await open(); const form = await fill();
    expect(screen.queryByRole("form", {name: "Request split-credit advertising settlement"})).not.toBeInTheDocument();
    fireEvent.click(within(form).getByRole("button", {name: "Request split-credit debit approval"}));
    expect(await within(form).findByRole("status")).toHaveTextContent("Split-credit debit requested");
    expect(requests[0]?.input).toEqual({domain: "POLICY", action: "RECONCILE_AD_SPLIT_CREDIT_DEBIT", target_id: original, reason: "Verify the independent physical debit against its actual credit", payload: {publisher_adjustment_reference: "publisher:correction-001", bank_debit_reference: "bank:physical-debit-001"}});
    fireEvent.click(within(form).getByRole("button", {name: "Start another split-credit debit request"}));
    expect(within(form).getByLabelText("Bank debit reference")).toHaveValue("");
  });
  it("preserves exact uncertain retry through a background configuration change and locks parent navigation", async () => {
    const {requests, client, setDisabled} = start({lose: true}); await open(); const form = await fill();
    fireEvent.click(within(form).getByRole("button", {name: "Request split-credit debit approval"}));
    expect(await within(form).findByRole("alert")).toHaveTextContent("could not be confirmed");
    expect(screen.getByRole("button", {name: "Refresh split-credit settlements"})).toBeDisabled();
    expect(screen.getByRole("button", {name: "View actual bank credits"})).toBeDisabled();
    expect(within(form).getByLabelText("Bank debit reference")).toBeDisabled();
    setDisabled(true);
    await client.refetchQueries({queryKey: ["admin", "advertising", "split-debits"]});
    fireEvent.click(within(form).getByRole("button", {name: "Retry original split-credit debit request"}));
    await waitFor(() => {expect(requests).toHaveLength(2);});
    expect(requests[1]).toEqual(requests[0]);
    expect(await within(form).findByRole("status")).toHaveTextContent("A different authorized administrator");
    expect(screen.getByRole("button", {name: "View actual bank credits"})).toBeEnabled();
    expect(within(form).getByRole("button", {name: "Start another split-credit debit request"})).toBeDisabled();
  });
  it.each([{mismatch: true}, {missingBinding: true}])("retains an unmatched or unbound proposal for exact recovery: %j", async options => {
    start(options); await open(); const form = await fill();
    fireEvent.click(within(form).getByRole("button", {name: "Request split-credit debit approval"}));
    expect(await within(form).findByRole("alert")).toHaveTextContent("could not be matched");
    expect(within(form).getByRole("button", {name: "Retry original split-credit debit request"})).toBeEnabled();
    expect(screen.getByRole("button", {name: "View split-settlement recoveries"})).toBeDisabled();
  });
  it("pages scoped history and returns to its first page", async () => {
    const {urls} = start({paged: true, disabled: true}); await open();
    fireEvent.click(await screen.findByRole("button", {name: "Older physical debit corrections"}));
    expect(await screen.findByText("INR 12.34")).toBeVisible();
    expect(urls).toContain(`/admin/api/v1/advertising/split-credit-debits?original_change_id=${original}&before_change_id=${debit}`);
    fireEvent.click(screen.getByRole("button", {name: "Previous physical debit corrections"}));
    expect(await screen.findByText("INR 100.00")).toBeVisible();
    fireEvent.click(screen.getByRole("button", {name: "Refresh physical debit corrections"}));
    await waitFor(() => {expect(urls.filter(url => url.endsWith(original)).length).toBeGreaterThan(1);});
  });
  it.each([{wrongParent: true}, {duplicate: true}, {invalidAmount: "9007199254740992"}, {invalidAmount: "0"}, {outage: true}])("does not present incomplete history as empty or enable corrections: %j", async options => {
    start(options); await open();
    expect(await screen.findByRole("alert")).toHaveTextContent("could not be verified");
    expect(screen.queryByText(/No physical bank debits/)).not.toBeInTheDocument();
    expect(screen.queryByRole("form", {name: "Request split-credit advertising debit"})).not.toBeInTheDocument();
  });
  it("distinguishes unavailable history from a verified empty history", async () => {
    start({absent: true}); await open();
    expect(await screen.findByText("Physical debit history is unavailable for this settlement.")).toBeVisible();
    expect(screen.queryByText(/No physical bank debits/)).not.toBeInTheDocument();
  });
  it("allows an empty verified history to accept the first correction", async () => {
    start({empty: true}); await open();
    expect(await screen.findByText(/No physical bank debits/)).toBeVisible();
    expect(await screen.findByRole("button", {name: "Request split-credit debit approval"})).toBeEnabled();
  });
  it("requires current publication permission and fresh MFA", async () => {
    start({session: {...adminSession, assurance: {...adminSession.assurance, fresh_auth: false}}}); await open();
    expect(await screen.findByRole("button", {name: "Request split-credit debit approval"})).toBeDisabled();
    expect(screen.getByRole("link", {name: "Refresh MFA to request a split-credit debit"})).toBeVisible();
  });
});

function approval(options: {self?: boolean; malformed?: boolean; readOnly?: boolean; stale?: boolean; foreign?: boolean} = {}) {
  const baseline = operationPage.changes[0], requests: unknown[] = [];
  if (!baseline) throw new Error("Operation fixture missing");
  const session = {...adminSession, ...(options.readOnly ? {permissions: [{section: "PROGRAM_SETUP", action: "READ", allowed: true}]} : {}), ...(options.stale ? {assurance: {...adminSession.assurance, fresh_auth: false}} : {})};
  let change = {...baseline, country: options.foreign ? "SG" : "IN", requested_by: options.self ? session.subject_id : "independent-requester", command: {...baseline.command, domain: "POLICY" as const, action: "RECONCILE_AD_SPLIT_CREDIT_DEBIT", target_id: original, payload: {publisher_adjustment_reference: "publisher:correction-001", bank_debit_reference: "bank:physical-debit-001", binding_sha256: options.malformed ? "invalid" : "e".repeat(64)}}};
  vi.stubGlobal("fetch", vi.fn((input: unknown, init?: RequestInit) => {
    if (String(input).includes("/operations")) {
      if (init?.method === "POST") {requests.push(JSON.parse(typeof init.body === "string" ? init.body : "{}")); change = {...change, status: "EXECUTED", revision: 2}; return Promise.resolve(Response.json(change));}
      return Promise.resolve(Response.json({...operationPage, changes: [change]}));
    }
    return Promise.resolve(Response.json(session));
  }));
  render(<QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}><MemoryRouter initialEntries={["/operations"]}><App/></MemoryRouter></QueryClientProvider>);
  return requests;
}
describe("independent physical split-debit approval", () => {
  it("shows original and source references and sends the exact reviewed revision", async () => {
    const requests = approval(); fireEvent.click(await screen.findByText("Review", {exact: true}));
    expect(screen.getByText("publisher:correction-001")).toBeVisible();
    expect(screen.getByText("bank:physical-debit-001")).toBeVisible();
    screen.getAllByText(original).forEach(element => {expect(element).toBeVisible();});
    fireEvent.click(screen.getByRole("button", {name: "Approve"}));
    await waitFor(() => {expect(requests).toEqual([{expected_revision: 1}]);});
  });
  it.each([{malformed: true}, {readOnly: true}, {stale: true}, {foreign: true}])("denies approval without valid bound current authority: %j", async options => {
    approval(options); fireEvent.click(await screen.findByText("Review", {exact: true}));
    expect(screen.getByRole("button", {name: "Approve"})).toBeDisabled();
    if (!options.malformed) expect(screen.queryByText("bank:physical-debit-001")).not.toBeInTheDocument();
  });
  it("keeps the requester from approving their own physical correction", async () => {
    approval({self: true}); expect(await screen.findByText("Awaiting another administrator")).toBeVisible();
    expect(screen.queryByRole("button", {name: "Approve"})).not.toBeInTheDocument();
  });
});
