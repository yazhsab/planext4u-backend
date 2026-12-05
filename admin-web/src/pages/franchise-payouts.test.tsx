import {fireEvent, render, screen, waitFor} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import {QueryClient, QueryClientProvider} from "@tanstack/react-query";
import {afterEach, describe, expect, it, vi} from "vitest";
import type {AdminOperationInput, FranchisePayoutWorkspace} from "../api/client";
import {adminSession, operationPage} from "../test/fixtures";
import {FranchisePayouts} from "./franchise-payouts";
import {franchiseMoney, minorToInput, moneyToMinor} from "./franchise-money";

const holder = "faea1fd9-56c5-4487-a32c-01f8b03e7294";
const id = "160de4c3-da78-44ac-990a-93a26621be98";
const bank = "bankref_012345678901234567890123456789ab";
const empty: FranchisePayoutWorkspace = {provider_configured: false, accounts: [], payouts: []};
const funded: FranchisePayoutWorkspace = {
  provider_configured: true,
  accounts: [{holder_id: holder, holder_name: "Verified franchise holder", bank_reference: bank, currency: "INR", earned_minor: 175000, paid_minor: 25000, reserved_minor: 50000, available_minor: 100000, debt_minor: 0, requires_reconciliation: false, bank_ready: true}],
  payouts: [{id, revision: 4, holder_id: holder, bank_reference: bank, amount_minor: 50000, currency: "INR", status: "QUEUED", attempt_count: 0, requires_reconciliation: false, can_cancel: true, can_retry: false, created_at: "2026-11-04T00:00:00Z", updated_at: "2026-11-04T00:00:00Z"}],
};
afterEach(() => {vi.restoreAllMocks(); vi.unstubAllGlobals();});
function start(view = funded, fresh = true, unavailable = false) {
  const requests: AdminOperationInput[] = [];
  let fail = unavailable;
  vi.stubGlobal("fetch", vi.fn((_input: unknown, init?: RequestInit) => {
    if (init?.method === "POST") {
      if (typeof init.body !== "string") throw new Error("Expected a JSON operation body");
      requests.push(JSON.parse(init.body) as AdminOperationInput);
      return Promise.resolve(Response.json(operationPage.changes[0]));
    }
    return Promise.resolve(fail ? new Response("unavailable", {status: 503}) : Response.json(view));
  }));
  const session = {...adminSession, assurance: {...adminSession.assurance, fresh_auth: fresh}};
  render(<QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}><FranchisePayouts session={session}/></QueryClientProvider>);
  return {requests, recover: () => {fail = false;}};
}

describe("franchise payout authority in the UI", () => {
  it("keeps large values and individual minor units exact", () => {
    expect(moneyToMinor("90071992547409.91")).toBe(Number.MAX_SAFE_INTEGER);
    expect(() => moneyToMinor("90071992547409.92")).toThrow("too large");
    expect(franchiseMoney(Number.MAX_SAFE_INTEGER)).toMatch(/409\.91$/);
    expect(minorToInput(Number.MAX_SAFE_INTEGER)).toBe("90071992547409.91");
    expect(franchiseMoney(-1)).toBe("-₹0.01");
  });
  it("shows unavailable transfers and never invents an accrued balance", async () => {
    start(empty);
    expect(await screen.findByText("No accrued holder balances yet.")).toBeVisible();
    expect(screen.getByText(/Bank transfers are unavailable/)).toBeVisible();
    expect(screen.getByRole("button", {name: "Request payout approval"})).toBeDisabled();
  });
  it("requests exact money for a server-verified holder and bank reference", async () => {
    const {requests} = start();
    await screen.findByText("Bank verified");
    await userEvent.selectOptions(screen.getByLabelText("Payout holder"), `${holder}:INR`);
    await userEvent.type(screen.getByLabelText("Payout amount"), "100.01");
    await userEvent.type(screen.getByLabelText("Payout approval reason"), "Verified monthly franchise entitlement");
    await userEvent.click(screen.getByRole("button", {name: "Request payout approval"}));
    await screen.findByRole("status");
    expect(requests[0]).toMatchObject({domain: "FRANCHISE", action: "REQUEST_PAYOUT", payload: {holder_id: holder, bank_reference: bank, amount_minor: 10001, currency: "INR"}});
    expect(screen.getByRole("status")).toHaveTextContent("does not confirm a bank transfer");
    expect(screen.getByRole("button", {name: "Request payout approval"})).toBeDisabled();
    expect(JSON.stringify(requests)).not.toContain("destination_reference");
    expect(screen.queryByRole("button", {name: /mark.*paid/i})).not.toBeInTheDocument();
  });
  it.each(["0", "1000.01", "1.001"])("rejects invalid or overdrawn payout amount %s before submission", async value => {
    const {requests} = start();
    await screen.findByText("Bank verified");
    await userEvent.selectOptions(screen.getByLabelText("Payout holder"), `${holder}:INR`);
    await userEvent.type(screen.getByLabelText("Payout amount"), value);
    await userEvent.type(screen.getByLabelText("Payout approval reason"), "Verified monthly franchise entitlement");
    await userEvent.click(screen.getByRole("button", {name: "Request payout approval"}));
    expect(await screen.findByRole("alert")).toBeVisible();
    expect(requests).toHaveLength(0);
  });
  it("blocks unreconciled or indebted holders and shows retained debt", async () => {
    start({...funded, accounts: funded.accounts.map(a => ({...a, debt_minor: 175000, requires_reconciliation: true}))});
    expect(await screen.findByText("Debt ₹1,750.00")).toBeVisible();
    expect(screen.getByRole("button", {name: "Request payout approval"})).toBeDisabled();
    expect(screen.queryByRole("option", {name: /available/})).not.toBeInTheDocument();
  });
  it("uses a revisioned independent cancellation before dispatch", async () => {
    const {requests} = start();
    await screen.findByText("Bank verified");
    await userEvent.selectOptions(screen.getByLabelText("Payout to manage"), id);
    await userEvent.type(screen.getByLabelText("Payout change reason"), "Cancel this unsubmitted approved request");
    await userEvent.click(screen.getByRole("button", {name: "Request payout change approval"}));
    await waitFor(() => {expect(requests[0]).toMatchObject({action: "CANCEL_PAYOUT", target_id: id, payload: {payout_id: id, expected_revision: 4}});});
  });
  it("offers reconciliation only for an ambiguous transfer", async () => {
    const {requests} = start({...funded, payouts: funded.payouts.map(p => ({...p, status: "REQUIRES_REVIEW", can_cancel: false, can_retry: true, requires_reconciliation: true}))});
    await screen.findByText("Bank verified");
    await userEvent.selectOptions(screen.getByLabelText("Payout to manage"), id);
    expect(screen.queryByRole("option", {name: "Cancel before bank submission"})).not.toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Payout change reason"), "Verify the existing transfer with its provider");
    await userEvent.click(screen.getByRole("button", {name: "Request payout change approval"}));
    await waitFor(() => {expect(requests[0]).toMatchObject({action: "RETRY_PAYOUT", payload: {payout_id: id, expected_revision: 4}});});
  });
  it("requires fresh MFA for both request and cancellation", async () => {
    start(funded, false);
    await screen.findByText("Bank verified");
    await userEvent.selectOptions(screen.getByLabelText("Payout holder"), `${holder}:INR`);
    await userEvent.selectOptions(screen.getByLabelText("Payout to manage"), id);
    expect(screen.getByRole("button", {name: "Request payout approval"})).toBeDisabled();
    expect(screen.getByRole("button", {name: "Request payout change approval"})).toBeDisabled();
    expect(screen.getByRole("link", {name: /Refresh MFA/})).toBeVisible();
  });
  it("recovers read failures without submitting a financial command", async () => {
    const {recover, requests} = start(funded, true, true);
    await screen.findByText("Payout balances could not be loaded.");
    recover();
    fireEvent.click(screen.getByRole("button", {name: "Retry payout balances"}));
    expect(await screen.findByText("Bank verified")).toBeVisible();
    expect(requests).toHaveLength(0);
  });
});
