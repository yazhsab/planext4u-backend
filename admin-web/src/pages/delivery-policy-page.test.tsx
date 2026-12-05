import {fireEvent, render, screen, within, waitFor} from "@testing-library/react";
import {QueryClient, QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter, Outlet, Route, Routes} from "react-router";
import {afterEach, describe, expect, it, vi} from "vitest";
import {type AdminOperationInput, type AdminSession} from "../api/client";
import {type DeliveryPolicy} from "../api/delivery-policy";
import {adminSession, operationPage} from "../test/fixtures";
import {DeliveryPolicyPage} from "./delivery-policy-page";

const id = "10000000-0000-4000-8000-000000000001";
const policy: DeliveryPolicy = {id, revision: 4, currency: "INR", enabled: false, base_earning_minor: 5000, per_km_minor: 200, maximum_earning_minor: 10000, otp_ttl_seconds: 900};
afterEach(() => {vi.restoreAllMocks(); vi.unstubAllGlobals();});
function start(options: {session?: AdminSession; empty?: boolean; unavailable?: boolean} = {}) {
  const requests: AdminOperationInput[] = []; let fail = options.unavailable ?? false;
  vi.stubGlobal("fetch", vi.fn((_input: unknown, init?: RequestInit) => {
    if (init?.method === "POST") {
      if (typeof init.body !== "string") throw new Error("Missing operation body");
      requests.push(JSON.parse(init.body) as AdminOperationInput);
      return Promise.resolve(Response.json(operationPage.changes[0]));
    }
    return Promise.resolve(fail ? new Response("unavailable", {status: 503}) : Response.json({country: "IN", policies: options.empty ? [] : [policy], jobs: [], has_more: false}));
  }));
  render(<QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}><MemoryRouter><Routes><Route element={<Outlet context={options.session ?? adminSession}/>}><Route index element={<DeliveryPolicyPage/>}/></Route></Routes></MemoryRouter></QueryClientProvider>);
  return {requests, recover: () => {fail = false;}};
}
function change(root: HTMLElement, label: string, value: string) {fireEvent.change(within(root).getByLabelText(label), {target: {value}});}
async function submit(form: HTMLElement) {
  change(form, "Approval reason", "Independently approved original rider earning agreement");
  fireEvent.submit(form);
  await waitFor(() => {expect(within(form).queryByRole("status") ?? within(form).queryByRole("alert")).not.toBeNull();});
}
describe("governed warehouse dispatch tariff", () => {
  it("binds exact earning amounts and code lifetime to the current revision", async () => {
    const {requests} = start(); const form = await screen.findByRole("form");
    change(form, "Base rider earning", "100.01"); change(form, "Rider earning per kilometre", "2.03"); change(form, "Maximum gross rider earning", "500.06");
    fireEvent.click(within(form).getByLabelText("Enable this tariff for automatic warehouse dispatch"));
    await submit(form);
    expect(requests[0]).toMatchObject({domain: "SETTLEMENT", action: "SET_QCOMMERCE_DISPATCH_POLICY", target_id: id, payload: {expected_revision: 4, currency: "INR", base_earning_minor: 10001, per_km_minor: 203, maximum_earning_minor: 50006, otp_ttl_seconds: 900, enabled: true}});
    expect(JSON.stringify(requests)).not.toMatch(/key_ring|ciphertext|delivery_code/);
  });
  it("preserves the country currency scope for an existing policy", async () => {
    start(); const form = await screen.findByRole("form");
    expect(within(form).getByLabelText("Tariff currency")).toHaveAttribute("readonly");
    expect(screen.getByText("No warehouse dispatch work yet.")).toBeVisible();
  });
  it("leaves an unconfigured tariff disabled with no invented rates", async () => {
    start({empty: true}); const form = await screen.findByRole("form");
    expect(within(form).getByLabelText("Base rider earning")).toHaveValue("");
    expect(within(form).getByLabelText("Enable this tariff for automatic warehouse dispatch")).not.toBeChecked();
    expect(screen.getByText("No automatic delivery tariffs have been approved.")).toBeVisible();
  });
  it("rejects an earning maximum below the approved base", async () => {
    const {requests} = start(); const form = await screen.findByRole("form");
    change(form, "Maximum gross rider earning", "49.99"); await submit(form);
    expect(within(form).getByRole("alert")).toHaveTextContent("maximum at least equal"); expect(requests).toHaveLength(0);
  });
  it("rejects unsupported delivery-code lifetime", async () => {
    const {requests} = start(); const form = await screen.findByRole("form");
    change(form, "Delivery code validity in minutes", "4"); await submit(form);
    expect(within(form).getByRole("alert")).toHaveTextContent("between 5 and 1,440"); expect(requests).toHaveLength(0);
  });
  it("requires current MFA and publish permission", async () => {
    start({session: {...adminSession, assurance: {...adminSession.assurance, fresh_auth: false}}});
    await screen.findByRole("form"); expect(screen.getByRole("button", {name: "Request independent approval"})).toBeDisabled();
  });
  it("does not read financial setup without the required capability", async () => {
    start({session: {...adminSession, capabilities: []}});
    expect(await screen.findByRole("heading", {name: "Access restricted"})).toBeVisible(); expect(fetch).not.toHaveBeenCalled();
  });
  it("recovers an unavailable policy source", async () => {
    const state = start({unavailable: true}); await screen.findByRole("heading", {name: "Delivery policies unavailable"});
    state.recover(); fireEvent.click(screen.getByRole("button", {name: "Try again"})); expect(await screen.findByRole("form")).toBeVisible();
  });
});
