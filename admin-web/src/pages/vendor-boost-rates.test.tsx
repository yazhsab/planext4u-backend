import {fireEvent, render, screen, waitFor, within} from "@testing-library/react";
import {QueryClient, QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter, Outlet, Route, Routes} from "react-router";
import {afterEach, describe, expect, it, vi} from "vitest";
import {type AdminOperationChange, type AdminOperationInput, type AdminSession} from "../api/client";
import {vendorBoostRateAction} from "../api/vendor-boost-rates";
import {adminSession, operationPage} from "../test/fixtures";
import {OperationsPage} from "./operations-page";
import {PromotionsPage} from "./promotions-page";

const route = "/admin/api/v1/promotions/vendor-boost-rates";
const rateID = "7143de7c-421b-4147-ab19-30dfd4af0001";
const evidence = "a".repeat(64);
const scope = {placement_code: "HOME_BANNER", duration_seconds: 3600};
const published = {id: rateID, revision: 2, state: "AVAILABLE", currency: "INR", price_minor: 12050,
  effective_at: "2037-01-02T09:00:00.000456Z", expires_at: "2037-01-02T09:00:00.000457Z", evidence_sha256: evidence};
const permitted: AdminSession = {...adminSession, permissions: [
  {section: "COMMUNICATIONS", action: "READ", allowed: true},
  {section: "COMMUNICATIONS", action: "PUBLISH", allowed: true},
]};
const baseChange = operationPage.changes[0];
if (!baseChange) throw new Error("Missing operation fixture");
const pending: AdminOperationChange = {...baseChange, requested_by: "independent-requester", country: "IN", status: "PENDING_APPROVAL",
  command: {...baseChange.command, target_id: rateID, domain: "CAMPAIGN", action: vendorBoostRateAction,
    payload: {...scope, expected_revision: 2, state: "AVAILABLE", currency: "INR", price_minor: 12345,
      effective_at: "2037-01-03T09:01:00.123456Z", expires_at: "2037-01-04T09:01:00.123456Z", evidence_sha256: evidence}}};

type Options = {
  page?: "promotions" | "operations";
  session?: AdminSession;
  enabled?: boolean;
  stale?: boolean;
  wrongScope?: boolean;
  change?: AdminOperationChange;
  failFirst?: boolean;
};

function start({page = "promotions", session = permitted, enabled = true, stale, wrongScope, change = pending, failFirst}: Options = {}) {
  const submits: {input: AdminOperationInput; correlation: string | null}[] = [];
  const decisions: unknown[] = [];
  const reads: string[] = [];
  let row = change;
  vi.stubGlobal("fetch", vi.fn((input: string, init?: RequestInit) => {
    const url = new URL(input, "http://localhost");
    if (url.pathname === route) {
      reads.push(url.search);
      return Promise.resolve(Response.json({
        enabled, country: wrongScope && url.search ? "NG" : session.selected_country,
        ...(url.search ? scope : {}),
        head: enabled && url.search ? {...published, revision: stale ? 3 : published.revision, currency: session.selected_country === "NG" ? "NGN" : "INR"} : null,
      }));
    }
    if (url.pathname === "/admin/api/v1/promotions") return Promise.resolve(Response.json({enabled: false, items: []}));
    if (url.pathname === "/admin/api/v1/operations" && init?.method !== "POST") return Promise.resolve(Response.json({changes: [row]}));
    if (url.pathname === "/admin/api/v1/operations" && typeof init?.body === "string") {
      const command = JSON.parse(init.body) as AdminOperationInput;
      submits.push({input: command, correlation: new Headers(init.headers).get("X-Correlation-ID")});
      if (failFirst && submits.length === 1) return Promise.resolve(new Response("Temporary failure", {status: 503}));
      return Promise.resolve(Response.json({...pending, requested_by: session.subject_id, country: session.selected_country,
        command: {...command, correlation_id: "test-boost-correlation"}}));
    }
    if (url.pathname.endsWith("/approve") && typeof init?.body === "string") {
      decisions.push(JSON.parse(init.body));
      row = {...row, status: "EXECUTED", revision: row.revision + 1, approved_by: session.subject_id};
      return Promise.resolve(Response.json(row));
    }
    return Promise.resolve(new Response("Not found", {status: 404}));
  }));
  render(<QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}><MemoryRouter><Routes>
    <Route element={<Outlet context={session}/>}>
      <Route index element={page === "promotions" ? <PromotionsPage/> : <OperationsPage/>}/>
    </Route>
  </Routes></MemoryRouter></QueryClientProvider>);
  return {submits, decisions, reads};
}

function enter(form: HTMLElement, label: string, value: string) {
  fireEvent.change(within(form).getByLabelText(label), {target: {value}});
}

async function loadExactRate() {
  const lookup = await screen.findByRole("form", {name: "Find an approved Boost rate"});
  enter(lookup, "Placement code", scope.placement_code);
  enter(lookup, "Duration in seconds", String(scope.duration_seconds));
  fireEvent.submit(lookup);
  return screen.findByRole("form", {name: "Request vendor Boost rate publication"});
}

function fill(form: HTMLElement, state = "AVAILABLE", currency = "INR") {
  enter(form, "Rate availability", state);
  enter(form, "Effective from (UTC)", "2037-01-03T09:01");
  enter(form, "Evidence SHA-256", evidence);
  enter(form, "Verified reason", "Review this exact independently verified rate");
  if (state === "AVAILABLE") {
    enter(form, `Price (${currency})`, "123.45");
    enter(form, "Expires at (UTC)", "2037-01-04T09:01");
  }
}

async function openReview(label = "Review Boost rate") {
  const summary = await screen.findByText(label);
  const details = summary.closest("details");
  if (!details) throw new Error("Missing approval disclosure");
  details.open = true;
  fireEvent(details, new Event("toggle"));
  return within(details);
}

afterEach(() => {vi.unstubAllGlobals();});

describe("governed vendor Boost rates", () => {
  it("shows a disabled publication state without issuing a scope lookup", async () => {
    const {reads, submits} = start({enabled: false});
    expect(await screen.findByText("Boost rate publication is off for this workspace.")).toBeVisible();
    expect(screen.queryByRole("form", {name: "Request vendor Boost rate publication"})).not.toBeInTheDocument();
    expect(reads).toEqual([""]);
    expect(submits).toHaveLength(0);
  });

  it("loads the exact head with microsecond precision and submits explicit available terms", async () => {
    const {reads, submits} = start();
    const form = await loadExactRate();
    expect(screen.getByText(published.expires_at)).toBeVisible();
    expect(within(form).getByLabelText("Effective from (UTC)")).toHaveValue("");
    expect(within(form).queryByLabelText("Price (INR)")).not.toBeInTheDocument();
    fill(form);
    fireEvent.submit(form);
    expect(await screen.findByText("Boost rate approval requested.")).toBeVisible();
    expect(reads).toContain("?placement_code=HOME_BANNER&duration_seconds=3600");
    expect(submits[0]?.input).toMatchObject({domain: "CAMPAIGN", action: vendorBoostRateAction, payload: {
      ...scope, expected_revision: 2, state: "AVAILABLE", currency: "INR", price_minor: 12345, evidence_sha256: evidence,
      effective_at: "2037-01-03T09:01:00.000Z", expires_at: "2037-01-04T09:01:00.000Z",
    }});
  });

  it("keeps price and expiry absent when pausing an exact Nigeria rate", async () => {
    const {submits} = start({session: {...permitted, selected_country: "NG", allowed_countries: ["IN", "NG"]}});
    const form = await loadExactRate();
    fill(form, "PAUSED", "NGN");
    expect(within(form).queryByLabelText("Price (NGN)")).not.toBeInTheDocument();
    fireEvent.submit(form);
    await waitFor(() => {expect(submits).toHaveLength(1);});
    expect(submits[0]?.input.payload).toEqual({...scope, expected_revision: 2, state: "PAUSED", currency: "NGN", evidence_sha256: evidence,
      effective_at: "2037-01-03T09:01:00.000Z"});
  });

  it("reuses the exact target, payload and correlation after an uncertain response", async () => {
    const {submits} = start({failFirst: true});
    const form = await loadExactRate();
    fill(form);
    fireEvent.submit(form);
    fireEvent.click(await within(form).findByRole("button", {name: "Retry the exact rate request"}));
    expect(await screen.findByText("Boost rate approval requested.")).toBeVisible();
    expect(submits).toHaveLength(2);
    expect(submits[0]).toEqual(submits[1]);
    expect(submits[0]?.correlation).toMatch(/^[a-f0-9-]{36}$/);
  });

  it("keeps authoring disabled without fresh MFA or publication permission", async () => {
    const {submits} = start({session: {...permitted, assurance: {...permitted.assurance, mfa_satisfied: false}}});
    const form = await loadExactRate();
    expect(within(form).getByRole("button", {name: "Request Boost rate approval"})).toBeDisabled();
    expect(within(form).getByRole("link", {name: "Refresh MFA to request a Boost rate"})).toBeVisible();
    fireEvent.submit(form);
    expect(submits).toHaveLength(0);
  });

  it("shows exact pending evidence, verifies the head and posts only the approval revision", async () => {
    const {decisions} = start({page: "operations"});
    const review = await openReview();
    expect(review.getByText(evidence)).toBeVisible();
    expect(review.getByText("2037-01-03T09:01:00.123456Z")).toBeVisible();
    expect(review.getByText("₹123.45")).toBeVisible();
    const approve = review.getByRole("button", {name: "Approve Boost rate"});
    await waitFor(() => {expect(approve).toBeEnabled();});
    fireEvent.click(approve);
    await waitFor(() => {expect(decisions).toEqual([{expected_revision: pending.revision}]);});
    const receipt = await openReview("View Boost rate terms");
    expect(receipt.getByText(evidence)).toBeVisible();
    expect(receipt.getByText("Approved by", {exact: false})).toBeVisible();
  });

  it.each([{stale: true}, {wrongScope: true}, {enabled: false}])("blocks approval when the exact authority cannot be confirmed %#", async options => {
    const {decisions, reads} = start({page: "operations", ...options});
    const review = await openReview();
    await waitFor(() => {expect(reads).toContain("?placement_code=HOME_BANNER&duration_seconds=3600");});
    const approve = review.getByRole("button", {name: "Approve Boost rate"});
    expect(approve).toBeDisabled();
    fireEvent.click(approve);
    expect(decisions).toHaveLength(0);
  });

  it("does not expose evidence or decision controls without independent publication authority and fresh MFA", async () => {
    const {reads} = start({page: "operations", session: {...permitted, permissions: [{section: "COMMUNICATIONS", action: "READ", allowed: true}]}});
    const review = await openReview();
    expect(review.getByText("Communications publication permission is required to review these terms.")).toBeVisible();
    expect(review.queryByText(evidence)).not.toBeInTheDocument();
    expect(review.queryByRole("button", {name: "Approve Boost rate"})).not.toBeInTheDocument();
    expect(reads).toHaveLength(0);
  });
});
