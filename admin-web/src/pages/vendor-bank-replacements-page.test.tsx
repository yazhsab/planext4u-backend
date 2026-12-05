import {QueryClient, QueryClientProvider} from "@tanstack/react-query";
import {act, fireEvent, render, screen} from "@testing-library/react";
import {MemoryRouter, Outlet, Route, Routes} from "react-router";
import {afterEach, expect, it, vi} from "vitest";

import type {AdminSession} from "../api/client";
import {adminSession} from "../test/fixtures";
import {VendorBankReplacementsPage} from "./vendor-bank-replacements-page";

const id = "29c23128-53b4-49be-9e6c-96683f4de86a";
const proposal = {id, vendor_id: "2125d1bb-8a27-49c0-8c84-3406a421cdae", status: "PENDING_APPROVAL",
  expected_application_revision: 7, current_application_revision: 7, candidate_last4: "0421",
  created_at: "2026-11-06T07:00:00Z", updated_at: "2026-11-06T07:00:00Z"};
const session: AdminSession = {...adminSession, allowed_countries: ["IN", "NG"],
  permissions: ["PARTNER_HUB", "INTEGRATION_HUB"].flatMap(section => ["READ", "PUBLISH"].map(action => ({section, action, allowed: true}))),
};

function start(fetcher: ReturnType<typeof vi.fn<(url: string, init?: RequestInit) => Promise<Response>>>, current = session, queue?: unknown) {
  const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
  vi.stubGlobal("fetch", (url: string, init?: RequestInit) => url.startsWith("/admin/api/v1/vendor-bank-replacement-requests?")
    ? Promise.resolve(queue === undefined ? new Response("Queue unavailable", {status: 404}) : Response.json(queue)) : fetcher(url, init));
  const view = (scope: AdminSession) => <QueryClientProvider client={client}><MemoryRouter><Routes>
    <Route element={<Outlet context={scope}/>}><Route index element={<VendorBankReplacementsPage/>}/></Route>
  </Routes></MemoryRouter></QueryClientProvider>;
  const rendered = render(view(current));
  return {client, setSession: (next: AdminSession) => {rendered.rerender(view(next));}};
}

function preview(proposalID = id) {
  fireEvent.input(screen.getByLabelText("Proposal ID"), {target: {value: proposalID}});
  fireEvent.submit(screen.getByRole("form", {name: "Find a vendor bank proposal"}));
}

afterEach(() => {vi.unstubAllGlobals();});

it.each([
  {...session, selected_country: "NG"},
  {...session, permissions: undefined},
  {...session, permissions: session.permissions?.filter(permission => permission.section !== "INTEGRATION_HUB")},
])("blocks unscoped lookup before making an API call", current => {
  const fetcher = vi.fn(() => Promise.resolve(Response.json(proposal)));
  start(fetcher, current);
  expect(screen.getByText(/requires India access/)).toBeVisible();
  expect(screen.queryByLabelText("Proposal ID")).not.toBeInTheDocument();
  expect(fetcher).not.toHaveBeenCalled();
});

it("rejects the nil proposal ID before making a request", () => {
  const fetcher = vi.fn(() => Promise.resolve(Response.json(proposal)));
  start(fetcher);
  preview("00000000-0000-0000-0000-000000000000");
  expect(screen.getByRole("alert")).toHaveTextContent("Enter the exact vendor proposal ID");
  expect(fetcher).not.toHaveBeenCalled();
});

it("shows a read-only proposal and asks for MFA before submission", async () => {
  const fetcher = vi.fn(() => Promise.resolve(Response.json(proposal)));
  const {client} = start(fetcher, {...session, assurance: {...session.assurance, fresh_auth: false}});
  preview();
  expect(await screen.findByText("Ending in 0421")).toBeVisible();
  expect(screen.getByRole("link", {name: "Refresh MFA to request approval"})).toHaveAttribute("href", "/login?reauth=mfa");
  expect(screen.queryByRole("button", {name: "Request independent approval"})).not.toBeInTheDocument();
  expect(fetcher).toHaveBeenCalledWith(`/admin/api/v1/vendor-bank-replacement-requests/${id}`, expect.objectContaining({cache: "no-store"}));
  expect(JSON.stringify(client.getQueryCache().getAll().map(query => query.state.data))).not.toContain("0421");
});

it("never offers submission after managed access is declined", async () => {
  const fetcher = vi.fn(() => Promise.resolve(new Response("Forbidden", {status: 403})));
  start(fetcher);
  preview();
  expect(await screen.findByRole("alert")).toHaveTextContent("managed access to both hubs");
  expect(screen.queryByRole("button", {name: "Request independent approval"})).not.toBeInTheDocument();
  expect(fetcher).toHaveBeenCalledTimes(1);
});

it("labels an applied proposal's stored ending as the previous bank account", async () => {
  const fetcher = vi.fn(() => Promise.resolve(Response.json({...proposal, status: "APPLIED", current_last4: "1224", current_application_revision: 8, applied_application_revision: 8})));
  start(fetcher);
  preview();
  expect(await screen.findByText("Previous bank account")).toBeVisible();
  expect(screen.getByText("Ending in 1224")).toBeVisible();
  expect(screen.queryByRole("button", {name: "Request independent approval"})).not.toBeInTheDocument();
});

it.each([
  {items: [{...proposal, status: "CANCELLED"}]},
  {items: [proposal, proposal]},
  {items: [], next_cursor: id},
])("rejects an invalid queue response while retaining exact lookup", async queue => {
  const fetcher = vi.fn(() => Promise.resolve(Response.json(proposal)));
  start(fetcher, session, queue);
  expect(await screen.findByText(/Pending proposals could not be loaded/)).toBeVisible();
  expect(screen.queryByRole("table", {name: "Pending vendor bank replacement proposals"})).not.toBeInTheDocument();
  preview();
  expect(await screen.findByText("Ending in 0421")).toBeVisible();
});

it("aborts a preview on a country switch and drops a late result", async () => {
  let complete: ((response: Response) => void) | undefined;
  const response = new Promise<Response>(resolve => {complete = resolve;});
  const fetcher = vi.fn<(url: string, init?: RequestInit) => Promise<Response>>(() => response);
  const {setSession} = start(fetcher);
  preview();
  setSession({...session, selected_country: "NG"});
  expect(fetcher.mock.calls[0]?.[1]?.signal?.aborted).toBe(true);
  await act(async () => {complete?.(Response.json(proposal)); await response;});
  expect(screen.queryByText("Ending in 0421")).not.toBeInTheDocument();
});
