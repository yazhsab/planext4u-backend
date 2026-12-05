import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App } from "../app";
import { adminSession, operationPage } from "../test/fixtures";
import { moneyToMinor } from "./franchise-page";
import type { AdminSession, FranchiseWorkspace } from "../api/client";
const master = "bc0123dd-176b-4ea3-a14c-d2bc5e5975e5", mini = "73681775-5f04-4f49-86e8-7fef9365349a", micro = "54a41015-13cd-48ce-92a3-ab0057d1c8f3", batch = "160de4c3-da78-44ac-990a-93a26621be98", holder = "faea1fd9-56c5-4487-a32c-01f8b03e7294";
const empty: FranchiseWorkspace = { policy_version: "prd-finance-v1", centers: [], licenses: [], costs: [], statements: [], entries: [] };
const populated: FranchiseWorkspace = { ...empty, centers: [{ revision: 1, id: master, tier: "MASTER", name: "Chennai Master", postal_codes: ["600001"], radius_meters: 200000 }, { revision: 1, id: mini, parent_id: master, tier: "MINI", name: "Chennai Mini", postal_codes: ["600001"], radius_meters: 20000 }, { revision: 1, id: micro, parent_id: mini, tier: "MICRO", name: "Chennai Micro", postal_codes: ["600001"], radius_meters: 5000 }], statements: [{ requires_reconciliation: false, id: batch, state: "POSTED", currency: "INR", period: { starts_at: "2026-10-01T00:00:00Z", ends_at: "2026-11-01T00:00:00Z", policy_version: "prd-finance-v1" }, source_order_ids: [holder], source_order_count: 1, source_count: 1, source_references: [], net_profit_minor: 10000000, platform_retained_minor: 7600000, pools: [{ center_id: master, net_profit_minor: 10000000, pool: { tier: "MASTER", rate_basis_points: 700, amount_minor: 700000, unallocated_minor: 0, shares: [{ holder_id: holder, amount_minor: 700000 }] } }] }], entries: [{ id: holder, batch_id: batch, center_id: master, holder_id: holder, amount_minor: 700000, currency: "INR", kind: "ACCRUAL", created_at: "2026-11-02T00:00:00Z" }] };
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); });
function start(view = populated, session: AdminSession = adminSession, fail = false) {
    const requests: unknown[] = [];
    const fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const path = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
        if (path.includes("/operations") && init?.method === "POST") {
            if (typeof init.body === "string")
                requests.push(JSON.parse(init.body));
            return Promise.resolve(fail ? new Response("unavailable", { status: 503 }) : Response.json(operationPage.changes[0]));
        }
        if (path.includes("/franchise/payouts")) return Promise.resolve(Response.json({provider_configured:false,accounts:[],payouts:[]}));
        if (path.includes("/franchise"))
            return Promise.resolve(fail ? new Response("unavailable", { status: 503 }) : Response.json(view));
        return Promise.resolve(Response.json(session));
    });
    vi.stubGlobal("fetch", fetch);
    render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter initialEntries={["/franchise"]}><App /></MemoryRouter></QueryClientProvider>);
    return { requests, fetch };
}
async function choose(action: string) { await screen.findByRole("heading", { name: "Franchise finance" }); await userEvent.selectOptions(screen.getByLabelText("Operation"), action); await userEvent.type(screen.getByLabelText("Verified reason"), "Verified accounting and licence evidence"); }
async function submit() { await userEvent.click(screen.getByRole("button", { name: "Request independent approval" })); await screen.findByRole("status"); }
describe("franchise finance", () => {
    it("submits advertising costs without supplying revenue or a catalog alias", async () => {
        const {requests} = start();
        await choose("RECORD_PROFIT");
        await userEvent.selectOptions(screen.getByLabelText("Revenue source"), "ADVERTISING");
        await userEvent.type(screen.getByLabelText("Advertising allocation source reference"), holder);
        await userEvent.selectOptions(screen.getByLabelText("Micro centre"), micro);
        await userEvent.type(screen.getByLabelText("Accounting evidence reference"), "verified-advertising-costs");
        await submit();
        expect(requests[0]).toMatchObject({action: "RECORD_PROFIT", target_id: holder, payload: {source_kind: "ADVERTISING", source_id: holder, micro_center_id: micro}});
        expect(JSON.stringify(requests[0])).not.toMatch(/revenue_minor|source_snapshot|order_id/);
    });
    it("reads advertising costs and preserves their source identity during correction", async () => {
        const view: FranchiseWorkspace = {...populated, costs: [{source_kind: "ADVERTISING", source_id: holder, micro_center_id: micro, evidence_reference: "verified-advertising-costs", revision: 2, currency: "INR", revenue_minor: 20000000, recognized_at: "2026-10-20T00:00:00Z", costs: {cogs_minor: 0, supplier_payables_minor: 0, operating_expenses_minor: 12345, delivery_subsidies_minor: 0, taxes_minor: 0}}]};
        const {requests} = start(view);
        await choose("AMEND_PROFIT");
        await userEvent.selectOptions(screen.getByLabelText("Cost record to correct"), `ADVERTISING:${holder}`);
        expect(screen.getByLabelText("Operating expenses")).toHaveValue("123.45");
        await userEvent.type(screen.getByLabelText("Accounting evidence reference"), "reapproved-advertising-costs");
        await submit();
        expect(requests[0]).toMatchObject({action: "AMEND_PROFIT", target_id: holder, payload: {source_kind: "ADVERTISING", source_id: holder, expected_revision: 2, costs: {operating_expenses_minor: 12345}}});
        expect(JSON.stringify(requests[0])).not.toMatch(/revenue_minor|source_snapshot|order_id/);
    });
    it("shows approved inputs and preserves untouched costs when requesting a correction", async () => {
        const view: FranchiseWorkspace = {
            ...populated,
            licenses: [{id: holder, center_id: master, holder_id: holder, valid_from: "2026-10-01T00:00:00Z", verification_reference: "licence-evidence-001"}],
            costs: [{source_kind: "CATALOG", source_id: holder, order_id: holder, micro_center_id: micro, evidence_reference: "cost-evidence-001", revision: 2, currency: "INR", revenue_minor: 20000000, recognized_at: "2026-10-20T00:00:00Z", costs: {cogs_minor: 10000000, supplier_payables_minor: 12345, operating_expenses_minor: 0, delivery_subsidies_minor: 0, taxes_minor: 0}}],
        };
        const {requests} = start(view);
        await choose("AMEND_PROFIT");
        expect(screen.getByText("No end date")).toBeVisible();
        expect(screen.getByText("cost-evidence-001")).toBeVisible();
        await userEvent.selectOptions(screen.getByLabelText("Cost record to correct"), `CATALOG:${holder}`);
        expect(screen.getByLabelText("Cost of goods sold")).toHaveValue("100000.00");
        expect(screen.getByLabelText("Additional supplier payables")).toHaveValue("123.45");
        expect(screen.getByLabelText("Micro centre")).toHaveValue(micro);
        await userEvent.clear(screen.getByLabelText("Cost of goods sold"));
        await userEvent.type(screen.getByLabelText("Cost of goods sold"), "99999.99");
        await userEvent.type(screen.getByLabelText("Accounting evidence reference"), "corrected-ledger-002");
        await submit();
        await waitFor(() => { expect(requests[0]).toMatchObject({action: "AMEND_PROFIT", target_id: holder, payload: {expected_revision: 2, costs: {cogs_minor: 9999999, supplier_payables_minor: 12345}}}); });
        expect(JSON.stringify(requests[0])).not.toContain("revenue_minor");
    });
    it("preserves exact paise and rejects ambiguous money input", () => { expect(moneyToMinor("1750.00")).toBe(175000); expect(moneyToMinor("0.01")).toBe(1); expect(moneyToMinor("12.5")).toBe(1250); for (const v of ["-1", "1.001", "1e3", "₹10", "", "10000000000000000"])
        expect(() => moneyToMinor(v)).toThrow(); });
    it("shows real statements, sources, centre pools and the allocation ledger", async () => { start(); expect((await screen.findAllByText("Chennai Master"))[0]).toBeVisible(); await userEvent.click(screen.getByText("POSTED")); expect(screen.getByText(/1 source records/)).toBeVisible(); expect(screen.getByText("ACCRUAL")).toBeVisible(); expect(screen.getByText(holder)).toBeVisible(); await userEvent.click(screen.getByRole("button", { name: "Refresh" })); });
    it("uses useful empty states", async () => { start(empty); expect(await screen.findByText(/No centres have been approved/)).toBeVisible(); expect(screen.getByText(/No closed periods yet/)).toBeVisible(); expect(screen.getByText("No ledger entries yet.")).toBeVisible(); });
    it("does not fetch privileged data without the capability", async () => { const { fetch } = start(empty, { ...adminSession, capabilities: ["admin.shell.read"] }); expect(await screen.findByRole("heading", { name: "Access restricted" })).toBeVisible(); expect(fetch).toHaveBeenCalledTimes(1); });
    it("shows retry when the API fails", async () => { start(empty, adminSession, true); expect(await screen.findByRole("heading", { name: "Franchise finance unavailable" })).toBeVisible(); await userEvent.click(screen.getByRole("button", { name: "Try again" })); });
    it("requires fresh MFA before submission", async () => { start(empty, { ...adminSession, assurance: { ...adminSession.assurance, fresh_auth: false } }); await screen.findByRole("heading", { name: "Franchise finance" }); expect(screen.getByRole("button", { name: "Request independent approval" })).toBeDisabled(); expect(screen.getByText("Refresh MFA to submit an operation")).toBeVisible(); });
    it("queues publication for independent approval without claiming execution", async () => { const { requests } = start(); await choose("PUBLISH_FINANCIAL_RULES"); await submit(); await waitFor(() => { expect(requests).toHaveLength(1); }); expect(requests[0]).toMatchObject({ domain: "FRANCHISE", action: "PUBLISH_FINANCIAL_RULES", target_id: "prd-finance-v1", payload: { version: "prd-finance-v1" } }); expect(screen.getByText(/Submitted for independent approval/)).toBeVisible(); expect(screen.getByRole("button", { name: "Request independent approval" })).toBeDisabled(); });
    for (const tier of ["MASTER", "MINI", "MICRO"]) {
        it(`creates a ${tier} centre under the right parent`, async () => { const { requests } = start(); await choose("CREATE_CENTER"); await userEvent.type(screen.getByLabelText("Centre name"), "New centre"); await userEvent.selectOptions(screen.getByLabelText("Tier"), tier); if (tier !== "MASTER")
            await userEvent.selectOptions(screen.getByLabelText("Parent centre"), tier === "MINI" ? master : mini); await userEvent.type(screen.getByLabelText("Postal codes"), "600001, 600002"); await submit(); await waitFor(() => { expect(requests).toHaveLength(1); }); expect(requests[0]).toMatchObject({ action: "CREATE_CENTER", payload: { tier, name: "New centre", postal_codes: ["600001", "600002"], ...(tier !== "MASTER" ? { parent_id: tier === "MINI" ? master : mini } : {}) } }); });
    }
    it("queues a verified licence with a holder and effective time", async () => { const { requests } = start(); await choose("GRANT_LICENSE"); await userEvent.selectOptions(screen.getByLabelText("Centre"), master); await userEvent.type(screen.getByLabelText("Holder account reference"), holder); await userEvent.type(screen.getByLabelText("Verified licence evidence reference"), "license-evidence-001"); fireEvent.change(screen.getByLabelText("Valid from"), { target: { value: "2026-10-01T00:00" } }); await submit(); await waitFor(() => { expect(requests).toHaveLength(1); }); expect(requests[0]).toMatchObject({ action: "GRANT_LICENSE", payload: { holder_id: holder, center_id: master, verification_reference: "license-evidence-001" } }); });
    it("queues licence revocation", async () => { const { requests } = start(); await choose("REVOKE_LICENSE"); await userEvent.type(screen.getByLabelText("Licence reference"), holder); await submit(); await waitFor(() => { expect(requests[0]).toMatchObject({ action: "REVOKE_LICENSE", target_id: holder, payload: { license_id: holder } }); }); });
    it("converts cost inputs exactly and never accepts client revenue", async () => { const { requests } = start(); await choose("RECORD_PROFIT"); await userEvent.type(screen.getByLabelText("Completed order reference"), holder); await userEvent.selectOptions(screen.getByLabelText("Micro centre"), micro); await userEvent.type(screen.getByLabelText("Accounting evidence reference"), "ledger-evidence-001"); await userEvent.clear(screen.getByLabelText("Cost of goods sold")); await userEvent.type(screen.getByLabelText("Cost of goods sold"), "1000.01"); await submit(); await waitFor(() => { expect(requests).toHaveLength(1); }); expect(requests[0]).toMatchObject({ payload: { costs: { cogs_minor: 100001, operating_expenses_minor: 0, taxes_minor: 0 } } }); expect(JSON.stringify(requests[0])).not.toContain("revenue_minor"); });
    it("rejects an invalid cost before sending a command", async () => { const { requests } = start(); await choose("RECORD_PROFIT"); await userEvent.type(screen.getByLabelText("Completed order reference"), holder); await userEvent.selectOptions(screen.getByLabelText("Micro centre"), micro); await userEvent.type(screen.getByLabelText("Accounting evidence reference"), "ledger-evidence-001"); await userEvent.clear(screen.getByLabelText("Cost of goods sold")); await userEvent.type(screen.getByLabelText("Cost of goods sold"), "1.001"); await userEvent.click(screen.getByRole("button", { name: "Request independent approval" })); expect(await screen.findByRole("alert")).toHaveTextContent("two decimal places"); expect(requests).toHaveLength(0); });
    it("closes an explicit exclusive financial interval", async () => { const { requests } = start(); await choose("POST_DISTRIBUTION"); fireEvent.change(screen.getByLabelText("Period start"), { target: { value: "2026-10-01T00:00" } }); fireEvent.change(screen.getByLabelText("Period end exclusive"), { target: { value: "2026-11-01T00:00" } }); await submit(); await waitFor(() => { expect(requests[0]).toMatchObject({ action: "POST_DISTRIBUTION", payload: { policy_version: "prd-finance-v1", } }); }); });
    it("queues radius changes against the selected revision", async () => { const { requests } = start(); await choose("UPDATE_CENTER_RADIUS"); await userEvent.selectOptions(screen.getByLabelText("Centre"), micro); await userEvent.type(screen.getByLabelText("New radius in metres"), "6000"); await submit(); await waitFor(() => { expect(requests[0]).toMatchObject({ action: "UPDATE_CENTER_RADIUS", target_id: micro, payload: { center_id: micro, expected_revision: 1, radius_meters: 6000 } }); }); });
    it("flags statements whose source receipts need reconciliation", async () => { const view = { ...populated, statements: populated.statements.map(s => ({ ...s, requires_reconciliation: true })) }; start(view); await screen.findByText("Review required"); await userEvent.click(screen.getByText("Review required")); expect(screen.getByRole("alert")).toHaveTextContent("Source revenue or completion records changed"); });
    it("reverses a selected posted statement", async () => { const { requests } = start(); await choose("REVERSE_DISTRIBUTION"); await userEvent.selectOptions(screen.getByLabelText("Posted statement"), batch); await submit(); await waitFor(() => { expect(requests[0]).toMatchObject({ action: "REVERSE_DISTRIBUTION", target_id: batch, payload: { batch_id: batch } }); }); });
});
