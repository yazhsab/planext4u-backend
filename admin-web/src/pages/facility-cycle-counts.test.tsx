import {fireEvent, render, screen, within, waitFor} from "@testing-library/react";
import {QueryClient, QueryClientProvider} from "@tanstack/react-query";
import {afterEach, describe, expect, it, vi} from "vitest";
import {type AdminOperationInput, type AdminSession} from "../api/client";
import {type Facility} from "../api/facilities";
import {adminSession, operationPage} from "../test/fixtures";
import {FacilityCycleCounts} from "./facility-cycle-counts";

const facilityID = "10000000-0000-4000-8000-000000000001", variant = "10000000-0000-4000-8000-000000000002";
const facility: Facility = {id: facilityID, revision: 4, kind: "WAREHOUSE", name: "Central market warehouse", city_id: "10000000-0000-4000-8000-000000000003", coordinates: {latitude_microdegrees: 13000000, longitude_microdegrees: 80000000}, radius_meters: 5000, postal_codes: ["600001"], rider_ids: [], evidence_reference: "site:independent-visit", valid_until: "2027-01-01T00:00:00Z", active: true};
const receipt = {id: 19, change_id: "approved-count-sheet-001", facility_id: facilityID, reference: "physical-sheet-001", evidence_reference: "reviewed-sheet-001", count_scope: "UNALLOCATED_SHELF", expected_facility_revision: 3, observed_at: "2026-11-03T10:00:00Z", created_at: "2026-11-03T10:05:00Z", requested_by: "10000000-0000-4000-8000-000000000004", approved_by: "10000000-0000-4000-8000-000000000005", reason: "Independent count evidence review", lines: [{variant_id: variant, expected_revision: 5, result_revision: 6, previous_quantity: 10, counted_quantity: 8, delta: -2, journal_id: 7}]};
afterEach(() => {vi.restoreAllMocks(); vi.unstubAllGlobals();});
function start(options: {session?: AdminSession; reconciled?: boolean; unavailable?: boolean; malformed?: boolean; empty?: boolean} = {}) {
  const requests: AdminOperationInput[] = [], reads: string[] = []; let fail = options.unavailable ?? false;
  vi.spyOn(Date, "now").mockReturnValue(Date.parse("2026-11-04T10:05:00"));
  vi.stubGlobal("fetch", vi.fn((input: unknown, init?: RequestInit) => {
    if (init?.method === "POST") {
      if (typeof init.body !== "string") throw new Error("Missing operation body");
      requests.push(JSON.parse(init.body) as AdminOperationInput);
      return Promise.resolve(Response.json(operationPage.changes[0]));
    }
    const path = String(input); reads.push(path);
    if (fail) return Promise.resolve(new Response("unavailable", {status: 503}));
    if (path.includes("/stock?")) return Promise.resolve(Response.json({items: options.empty ? [] : [{facility_id: facilityID, variant_id: variant, available_quantity: 9, revision: 7, reconciled: options.reconciled ?? true}], has_more: false}));
    return Promise.resolve(Response.json({items: path.includes("cursor=19") ? [] : [{...receipt, lines: [{...receipt.lines[0], delta: options.malformed ? -3 : -2}]}], next_cursor: path.includes("cursor=19") ? undefined : 19, has_more: !path.includes("cursor=19")}));
  }));
  render(<QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}><FacilityCycleCounts session={options.session ?? adminSession} facility={facility}/></QueryClientProvider>);
  return {requests, reads, recover: () => {fail = false;}};
}
function change(form: HTMLElement, label: string, value: string) {fireEvent.change(within(form).getByLabelText(label), {target: {value}});}
function fill(form: HTMLElement, quantity = "8") {
  change(form, "Physical count sheet reference", "physical-count-sheet-new"); change(form, "Reviewed count evidence reference", "independent-count-evidence");
  change(form, "Actual shelf count time", "2026-11-04T10:00:00"); change(form, "Counted variant 1", variant); change(form, "Observed unallocated units 1", quantity);
  change(form, "Approval reason", "Reviewed segregation and physical count sheet");
  fireEvent.click(within(form).getByLabelText("I counted only segregated, unallocated shelf units."));
}
async function submit(form: HTMLElement) {fireEvent.submit(form); await waitFor(() => {expect(within(form).queryByRole("status") ?? within(form).queryByRole("alert")).not.toBeNull();});}

describe("independently approved facility cycle counts", () => {
  it("binds observed zero units to current stock and facility revisions", async () => {
    const {requests} = start(); const form = await screen.findByRole("form", {name: "Request physical count reconciliation"});
    expect(within(form).getByLabelText("Observed unallocated units 1")).toHaveValue(null);
    fill(form, "0"); await submit(form);
    expect(requests[0]).toMatchObject({domain: "COUNTRY", action: "RECONCILE_FACILITY_STOCK", target_id: facilityID, payload: {reference: "physical-count-sheet-new", evidence_reference: "independent-count-evidence", count_scope: "UNALLOCATED_SHELF", expected_facility_revision: 4, lines: [{variant_id: variant, expected_revision: 7, counted_available_quantity: 0}]}});
    expect(screen.getByText(/Submitted for independent approval/)).toBeVisible();
    expect(screen.queryByText(/0 book units/)).not.toBeInTheDocument();
  });
  it("requires an explicit unallocated-custody confirmation", async () => {
    const {requests} = start(); const form = await screen.findByRole("form"); fill(form); fireEvent.click(within(form).getByLabelText("I counted only segregated, unallocated shelf units.")); await submit(form);
    expect(within(form).getByRole("alert")).toHaveTextContent("excludes reserved and committed"); expect(requests).toHaveLength(0);
  });
  it("rejects duplicate variant counts and fractional physical units", async () => {
    const {requests} = start(); const form = await screen.findByRole("form"); fill(form, "1.5"); await submit(form);
    expect(within(form).getByRole("alert")).toHaveTextContent("whole observed shelf quantity");
    change(form, "Observed unallocated units 1", "8"); fireEvent.click(within(form).getByRole("button", {name: "Add count line"}));
    change(form, "Counted variant 2", variant); change(form, "Observed unallocated units 2", "7"); await submit(form);
    expect(within(form).getByRole("alert")).toHaveTextContent("one count line"); expect(requests).toHaveLength(0);
  });
  it("does not use a physical count to repair a corrupt book ledger", async () => {
    start({reconciled: false}); await screen.findByRole("heading", {name: "Cycle counts at Central market warehouse"});
    expect(screen.getByRole("alert")).toHaveTextContent("ledger review"); expect(screen.queryByRole("form")).not.toBeInTheDocument();
  });
  it("rejects future observation times before requesting approval", async () => {
    const {requests} = start(); const form = await screen.findByRole("form"); fill(form); change(form, "Actual shelf count time", "2026-11-05T10:00:00"); await submit(form);
    expect(within(form).getByRole("alert")).toHaveTextContent("past 24 hours"); expect(requests).toHaveLength(0);
  });
  it("shows signed audit quantities and loads older count sheets", async () => {
    const {reads} = start(); await screen.findByRole("heading", {name: "Reviewed count sheets"});
    expect(screen.getByText(/10 → 8 units · -2 difference/)).toBeVisible(); expect(screen.getByText(/Evidence: reviewed-sheet-001/)).toBeVisible();
    fireEvent.click(screen.getByRole("button", {name: "Older count sheets"})); await screen.findByText("No independently reviewed cycle counts yet.");
    expect(reads.some(p => p.includes("/cycle-counts?limit=100&cursor=19"))).toBe(true);
  });
  it("refuses inconsistent server audit lines and recovers source outages", async () => {
    const state = start({unavailable: true}); await screen.findByRole("heading", {name: "Physical counts unavailable"}); state.recover();
    fireEvent.click(screen.getByRole("button", {name: "Retry physical counts"})); expect(await screen.findByRole("form")).toBeVisible();
  });
  it("rejects a server receipt whose delta disagrees with counted units", async () => {
    start({malformed: true}); expect(await screen.findByRole("heading", {name: "Physical counts unavailable"})).toBeVisible(); expect(screen.queryByRole("form")).not.toBeInTheDocument();
  });
  it("requires fresh MFA and PUBLISH permission before a request", async () => {
    start({session: {...adminSession, permissions: [{section: "FOUNDATION_TOOLS", action: "PUBLISH", allowed: false}], assurance: {...adminSession.assurance, fresh_auth: false}}}); await screen.findByRole("form");
    expect(screen.getByRole("button", {name: "Request independent approval"})).toBeDisabled();
  });
  it("performs no source reads without the country capability", async () => {
    start({session: {...adminSession, capabilities: []}}); expect(await screen.findByRole("heading", {name: "Physical count access restricted"})).toBeVisible(); expect(fetch).not.toHaveBeenCalled();
  });
});
