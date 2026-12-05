import AxeBuilder from "@axe-core/playwright";
import {expect, test} from "@playwright/test";

import type {AdminOperationChange, AdminOperationInput, AdminSession} from "../src/api/client";
import {adminSession} from "../src/test/fixtures";

const session: AdminSession = {
  ...adminSession,
  allowed_countries: ["IN"],
  capabilities: ["admin.shell.read", "admin.policy.manage", "admin.operations.read"],
  permissions: ["READ", "PUBLISH"].map(action => ({section: "PROGRAM_SETUP", action, allowed: true})),
  navigation: [
    {id: "advertising", label: "Advertising", path: "/advertising", capability: "admin.policy.manage"},
    {id: "operations", label: "Operations", path: "/operations", capability: "admin.operations.read"},
  ],
};
const receiptID = `change-${"a".repeat(64)}`;
const pendingID = `change-${"b".repeat(64)}`;
const recordedAt = "2026-11-05T12:30:00Z";
const receipt = {
  id: receiptID, change_id: receiptID, provider: "ADMOB", currency: "INR", amount_minor: "900719925474099301",
  finalized_at: "2026-11-03T12:30:00Z", settled_at: "2026-11-04T12:30:00Z", recorded_at: recordedAt,
};
const advertisingWorkspace = {
  provider_configured: false, diagnostics_configured: false, report_state: "UNCONFIGURED",
  policies_truncated: false, reports_truncated: false, imports_truncated: false, diagnostics_truncated: false,
  policies: [], reports: [], imports: [], diagnostics: [], reports_basis: "GOOGLE_REPORTED_ESTIMATE", recognized_revenue: false,
};
const expected: AdminOperationInput = {
  domain: "POLICY", action: "RECONCILE_AD_CASH_RECEIPT", target_id: "advertising-cash-receipt",
  reason: "Match the finalized remittance and settled credit",
  payload: {remittance_reference: "ADMOB:Remittance-42", bank_movement_reference: "bank:Credit-37"},
};

test.use({serviceWorkers: "block"});

test("India netted deposits preserve history, exact retry and independent approval", async ({page}, testInfo) => {
  let activeSession = session;
  let pending: AdminOperationChange | undefined;
  const proposals: {input: AdminOperationInput; correlation: string}[] = [], decisions: unknown[] = [], unexpected: string[] = [];
  const historyID = "d".repeat(64);
  await page.route("**/admin/api/**", async route => {
    const request = route.request(), url = new URL(request.url()), method = request.method();
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/split-credit-settlements")return send({configured:false,items:[]});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/zero-cash-settlements")return send({configured:false,items:[]});
    if (method === "GET" && url.pathname === "/admin/api/v1/session") return send(activeSession);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising") return send(advertisingWorkspace);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/cash-receipts") {
      return send({configured: true, netting_configured: true, netting_history_available: true, items: [{...receipt,
        amount_minor: "70000", gross_amount_minor: "120000", netted_in_amount_minor: "50000", adjusted_amount_minor: "0", net_amount_minor: "120000"}]});
    }
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/cash-netting-history" && url.searchParams.get("receipt_change_id") === receiptID) {
      if (url.searchParams.get("direction") === "OUTGOING") return send({items: []});
      return send({items: [{id: historyID, netting_change_id: receiptID, original_change_id: pendingID, currency: "INR", amount_minor: "50000",
        finalized_at: "2026-11-03T12:30:00Z", recorded_at: recordedAt}]});
    }
    if (method === "POST" && url.pathname === "/admin/api/v1/operations") {
      const input = request.postDataJSON() as AdminOperationInput, correlation = request.headers()["x-correlation-id"] ?? "";
      proposals.push({input, correlation});
      expect(request.headers()["x-csrf-token"]).toBe(session.csrf_token);
      pending = {id: pendingID, revision: 1, tenant_id: "tenant-synthetic-001", country: "IN", requested_by: session.subject_id,
        command: {...input, correlation_id: correlation, payload: {...input.payload, binding_sha256: "e".repeat(64)}},
        risk: "HIGH", status: "PENDING_APPROVAL", created_at: recordedAt, updated_at: recordedAt};
      return proposals.length === 1 ? route.abort("failed") : send(pending, 201);
    }
    if (method === "GET" && url.pathname === "/admin/api/v1/operations") return send({changes: pending ? [pending] : []});
    if (method === "POST" && url.pathname === `/admin/api/v1/operations/${pendingID}/approve` && pending) {
      decisions.push(request.postDataJSON()); pending = {...pending, revision: 2, status: "EXECUTED"}; return send(pending);
    }
    unexpected.push(`${method} ${url.pathname}${url.search}`); return send({}, 404);
  });
  await page.goto("/advertising");
  await page.getByRole("button", {name: "View netting history"}).click();
  const history = page.getByRole("region", {name: "Netting history"});
  await expect(history.getByText("INR 500.00")).toBeVisible();
  await expect(history.locator("time").first()).toContainText("18:00:00 IST");
  await history.getByLabel("History view").selectOption("OUTGOING");
  await expect(history.getByText("No recorded corrections in this history view.")).toBeVisible();
  await history.getByLabel("History view").selectOption("INCOMING");
  await expect(history.getByText("INR 500.00")).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);
  const results = await new AxeBuilder({page}).analyze();
  expect(results.violations.filter(v => ["serious", "critical"].includes(v.impact ?? ""))).toEqual([]);
  await history.screenshot({path: testInfo.outputPath("india-netting-history.png")});
  const form = page.getByRole("form", {name: "Request advertising cash netting"});
  await form.getByLabel("Netted publisher remittance reference").fill("publisher:net-001");
  await form.getByLabel("Settled bank credit reference").fill("bank:net-001");
  await form.getByLabel("Approval reason").fill("Review the independently confirmed net deposit");
  await form.getByRole("button", {name: "Request netting approval"}).click();
  await expect(form.getByRole("alert")).toContainText("could not be confirmed");
  await expect(form.getByLabel("Settled bank credit reference")).toBeDisabled();
  await page.getByRole("button", {name: "Retry original netting request"}).click();
  await expect(form.getByRole("status")).toContainText("A different authorized administrator must approve it.");
  expect(proposals).toHaveLength(2); expect(proposals[1]).toEqual(proposals[0]);
  expect(proposals[0]?.input.payload).toEqual({remittance_reference: "publisher:net-001", bank_movement_reference: "bank:net-001"});
  expect(proposals[0]?.input.action).toBe("RECONCILE_AD_CASH_NETTING");
  await form.getByRole("link", {name: "Review privileged operations"}).click();
  await expect(page.getByText("Awaiting another administrator")).toBeVisible();
  activeSession = {...session, subject_id: "independent-netting-approver"};
  await page.goto("/operations");
  await page.getByText("Review", {exact: true}).click();
  await expect(page.getByText("publisher:net-001", {exact: true})).toBeVisible();
  await page.getByRole("button", {name: "Approve", exact: true}).click();
  await expect(page.getByText("Executed", {exact: true})).toBeVisible();
  expect(decisions).toEqual([{expected_revision: 1}]); expect(unexpected).toEqual([]);
});

test("India no-transfer settlements show zero cash and require independent approval", async ({page}, testInfo) => {
  let activeSession = session;
  let pending: AdminOperationChange | undefined;
  const proposals: {input: AdminOperationInput; correlation: string}[] = [], decisions: unknown[] = [], unexpected: string[] = [];
  const historyID = "d".repeat(64);
  await page.route("**/admin/api/**", async route => {
    const request = route.request(), url = new URL(request.url()), method = request.method();
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/split-credit-settlements")return send({configured:false,items:[]});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/zero-cash-settlements")return send({configured:true,items:[{id:receiptID,change_id:receiptID,kind:"ZERO_CASH_SETTLEMENT",provider:"ADMOB",currency:"INR",cash_amount_minor:"0",gross_amount_minor:"50000",remaining_amount_minor:"50000",finalized_at:receipt.finalized_at,confirmed_at:receipt.settled_at,recorded_at:recordedAt}]});
    if (method === "GET" && url.pathname === "/admin/api/v1/session") return send(activeSession);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising") return send(advertisingWorkspace);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/cash-receipts") {
      return send({configured:false,items:[]});
    }
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/cash-netting-history" && url.searchParams.get("receipt_change_id") === receiptID) {
      if (url.searchParams.get("direction") === "OUTGOING") return send({items: []});
      return send({items: [{id: historyID, netting_change_id: receiptID, original_change_id: pendingID, currency: "INR", amount_minor: "50000",settlement_kind:"ZERO_CASH_SETTLEMENT",
        finalized_at: "2026-11-03T12:30:00Z", recorded_at: recordedAt}]});
    }
    if (method === "POST" && url.pathname === "/admin/api/v1/operations") {
      const input = request.postDataJSON() as AdminOperationInput, correlation = request.headers()["x-correlation-id"] ?? "";
      proposals.push({input, correlation});
      expect(request.headers()["x-csrf-token"]).toBe(session.csrf_token);
      pending = {id: pendingID, revision: 1, tenant_id: "tenant-synthetic-001", country: "IN", requested_by: session.subject_id,
        command: {...input, correlation_id: correlation, payload: {...input.payload, binding_sha256: "e".repeat(64)}},
        risk: "HIGH", status: "PENDING_APPROVAL", created_at: recordedAt, updated_at: recordedAt};
      return proposals.length === 1 ? route.abort("failed") : send(pending, 201);
    }
    if (method === "GET" && url.pathname === "/admin/api/v1/operations") return send({changes: pending ? [pending] : []});
    if (method === "POST" && url.pathname === `/admin/api/v1/operations/${pendingID}/approve` && pending) {
      decisions.push(request.postDataJSON()); pending = {...pending, revision: 2, status: "EXECUTED"}; return send(pending);
    }
    unexpected.push(`${method} ${url.pathname}${url.search}`); return send({}, 404);
  });
  await page.goto("/advertising");
  await page.getByRole("button", {name: "View settlement recoveries"}).click();
  const history = page.getByRole("region", {name: "Netting history"});
  await expect(history.getByText("INR 500.00")).toBeVisible();
  await expect(history.locator("time").first()).toContainText("18:00:00 IST");
  await history.getByLabel("History view").selectOption("OUTGOING");
  await expect(history.getByText("No recorded corrections in this history view.")).toBeVisible();
  await history.getByLabel("History view").selectOption("INCOMING");
  await expect(history.getByText("INR 500.00")).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);
  const results = await new AxeBuilder({page}).analyze();
  expect(results.violations.filter(v => ["serious", "critical"].includes(v.impact ?? ""))).toEqual([]);
  const settlement=page.getByRole("region",{name:"No-transfer advertising settlements"});
  await expect(settlement.getByText("INR 0.00",{exact:true})).toBeVisible();
  await expect(settlement.getByText("No bank transfer",{exact:true}).first()).toBeVisible();
  await expect(page.getByRole("region",{name:"Reconciled cash receipts"}).getByRole("table")).toHaveCount(0);
  await settlement.screenshot({path:testInfo.outputPath("india-no-transfer-settlement.png")});
  const form = page.getByRole("form", {name: "Request zero-cash advertising settlement"});
  await form.getByLabel("Zero-cash publisher settlement reference").fill("publisher:net-001");
  await form.getByLabel("Independent no-transfer confirmation reference").fill("bank:net-001");
  await form.getByLabel("Approval reason").fill("Review the independently confirmed net deposit");
  await form.getByRole("button", {name: "Request zero-cash approval"}).click();
  await expect(form.getByRole("alert")).toContainText("could not be confirmed");
  await expect(form.getByLabel("Independent no-transfer confirmation reference")).toBeDisabled();
  await page.getByRole("button", {name: "Retry original zero-cash settlement request"}).click();
  await expect(form.getByRole("status")).toContainText("A different authorized administrator must approve it.");
  expect(proposals).toHaveLength(2); expect(proposals[1]).toEqual(proposals[0]);
  expect(proposals[0]?.input.payload).toEqual({publisher_settlement_reference: "publisher:net-001", account_confirmation_reference: "bank:net-001"});
  expect(proposals[0]?.input.action).toBe("RECONCILE_AD_ZERO_CASH_SETTLEMENT");
  await form.getByRole("link", {name: "Review privileged operations"}).click();
  await expect(page.getByText("Awaiting another administrator")).toBeVisible();
  activeSession = {...session, subject_id: "independent-netting-approver"};
  await page.goto("/operations");
  await page.getByText("Review", {exact: true}).click();
  await expect(page.getByText("publisher:net-001", {exact: true})).toBeVisible();
  await page.getByRole("button", {name: "Approve", exact: true}).click();
  await expect(page.getByText("Executed", {exact: true})).toBeVisible();
  expect(decisions).toEqual([{expected_revision: 1}]); expect(unexpected).toEqual([]);
});

test("netted advertising shows actual bank cash separately from its accounting basis", async ({page}, testInfo) => {
  const unexpected: string[] = [];
  await page.route("**/admin/api/**", async route => {
    const request = route.request();
    const url = new URL(request.url());
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/split-credit-settlements")return send({configured:false,items:[]});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/zero-cash-settlements")return send({configured:false,items:[]});
    if (request.method() === "GET" && url.pathname === "/admin/api/v1/session") return send(session);
    if (request.method() === "GET" && url.pathname === "/admin/api/v1/advertising") return send(advertisingWorkspace);
    if (request.method() === "GET" && url.pathname === "/admin/api/v1/advertising/cash-receipts" && !url.search) {
      return send({configured: false, adjustments_configured: false, items: [{...receipt, amount_minor: "70000",
        gross_amount_minor: "120000", netted_in_amount_minor: "50000", adjusted_amount_minor: "0", net_amount_minor: "120000"}]});
    }
    unexpected.push(`${request.method()} ${url.pathname}${url.search}`);
    return send({}, 404);
  });
  await page.goto("/advertising");
  const cash = page.getByRole("region", {name: "Reconciled cash receipts"});
  const table = cash.getByRole("table", {name: "Reconciled advertising cash receipts"});
  await expect(table.getByRole("columnheader", {name: "Cash received", exact: true})).toBeVisible();
  await expect(table.getByRole("columnheader", {name: "Recovered from prior receipts"})).toBeVisible();
  await expect(table.getByRole("columnheader", {name: "Gross accounting basis"})).toBeVisible();
  await expect(table.getByRole("columnheader", {name: "Remaining accounting balance"})).toBeVisible();
  await expect(table.getByRole("cell", {name: "INR 700.00", exact: true})).toBeVisible();
  await expect(table.getByRole("cell", {name: "INR 500.00", exact: true})).toBeVisible();
  await expect(table.getByRole("cell", {name: "INR 1,200.00", exact: true})).toHaveCount(2);
  await expect(table.locator("time").first()).toContainText("03 Nov 2026");
  await expect(table.locator("time").first()).toContainText("18:00:00 IST");
  await expect(cash.getByRole("form")).toHaveCount(0);
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);
  expect(await table.evaluate(element => element.scrollWidth > element.clientWidth)).toBe(false);
  const results = await new AxeBuilder({page}).analyze();
  expect(results.violations.filter(v => ["serious", "critical"].includes(v.impact ?? ""))).toEqual([]);
  await cash.screenshot({path: testInfo.outputPath("netted-deposit-accounting.png")});
  expect(unexpected).toEqual([]);
});

test("advertising cash receipts stay exact and a reconciliation request awaits independent approval", async ({page}) => {
  const proposals: {input: AdminOperationInput; csrf: string | undefined; correlation: string}[] = [];
  const unexpected: string[] = [];
  let pending: AdminOperationChange | undefined;
  await page.route("**/admin/api/**", async route => {
    const request = route.request();
    const url = new URL(request.url());
    const method = request.method();
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/split-credit-settlements")return send({configured:false,items:[]});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/zero-cash-settlements")return send({configured:false,items:[]});
    if (method === "GET" && url.pathname === "/admin/api/v1/session") return send(session);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising") return send(advertisingWorkspace);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/cash-receipts" && !url.search) {
      return send({configured: true, items: [receipt]});
    }
    if (method === "POST" && url.pathname === "/admin/api/v1/operations" && !url.search) {
      const input = request.postDataJSON() as AdminOperationInput;
      const correlation = request.headers()["x-correlation-id"] ?? "";
      proposals.push({input, csrf: request.headers()["x-csrf-token"], correlation});
      pending = {
        id: pendingID, revision: 1, tenant_id: "tenant-synthetic-001", country: session.selected_country,
        command: {...input, correlation_id: correlation, payload: {...input.payload, binding_sha256: "c".repeat(64)}},
        risk: "HIGH", status: "PENDING_APPROVAL", requested_by: session.subject_id, created_at: recordedAt, updated_at: recordedAt,
      };
      if (proposals.length === 1) return route.abort("failed");
      return send(pending, 201);
    }
    if (method === "GET" && url.pathname === "/admin/api/v1/operations") return send({changes: pending ? [pending] : []});
    unexpected.push(`${method} ${url.pathname}${url.search}`);
    return send({error: {code: "NOT_FOUND", message: "No browser fixture", correlation_id: "synthetic-unexpected", retryable: false}}, 404);
  });

  await page.goto("/advertising");
  await expect(page.getByRole("heading", {name: "Google-reported estimates"})).toBeVisible();
  const cash = page.getByRole("region", {name: "Reconciled cash receipts"});
  const table = cash.getByRole("table", {name: "Reconciled advertising cash receipts"});
  await expect(table.getByRole("cell", {name: "INR 9,007,199,254,740,993.01", exact: true})).toBeVisible();
  await expect(table.getByRole("rowheader", {name: receiptID})).toBeVisible();
  await expect(table.getByRole("columnheader", {name: "Net cash"})).toHaveCount(0);
  await expect(cash.getByRole("button", {name: "View debit history"})).toHaveCount(0);
  const results = await new AxeBuilder({page}).analyze();
  expect(results.violations.filter(violation => ["serious", "critical"].includes(violation.impact ?? ""))).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);

  const form = cash.getByRole("form", {name: "Request advertising cash reconciliation"});
  const remittance = form.getByLabel("Provider remittance reference");
  const bank = form.getByLabel("Bank movement reference");
  const submit = form.getByRole("button", {name: "Request reconciliation approval"});
  await remittance.fill("ADMOB:Remittance-42");
  await bank.fill("Invalid bank reference");
  await form.getByLabel("Approval reason").fill(expected.reason);
  await submit.click();
  await expect(form.getByRole("alert")).toContainText("Enter both exact reference IDs");
  expect(proposals).toHaveLength(0);

  await bank.fill("bank:Credit-37");
  await submit.click();
  await expect(form.getByRole("alert")).toContainText("The request outcome could not be confirmed");
  await expect(bank).toBeDisabled();
  await form.getByRole("button", {name: "Retry original reconciliation request"}).click();
  await expect(form.getByRole("status")).toContainText("Reconciliation requested. A different authorized administrator must approve it.");
  expect(proposals).toHaveLength(2);
  expect(proposals[0]).toEqual({input: expected, csrf: session.csrf_token, correlation: expect.stringMatching(/^admin-web-[a-f0-9-]{36}$/)});
  expect(proposals[1]).toEqual(proposals[0]);
  await expect(table.getByRole("row")).toHaveCount(2);

  await form.getByRole("link", {name: "Review privileged operations"}).click();
  const change = page.getByRole("row").filter({hasText: "Reconcile advertising cash receipt"});
  await expect(change.getByText("Pending Approval", {exact: true})).toBeVisible();
  await expect(change.getByText("Awaiting another administrator", {exact: true})).toBeVisible();
  await expect(change.getByRole("button", {name: "Approve", exact: true})).toHaveCount(0);
  expect(unexpected).toEqual([]);
});

test("cash debit history and an exact adjustment proposal stay bound to the original receipt", async ({page}) => {
  const debitID = `change-${"d".repeat(64)}`;
  const olderDebitID = `change-${"e".repeat(64)}`;
  const otherPendingID = `change-${"f".repeat(64)}`;
  const debit = {...receipt, id: debitID, change_id: debitID, amount_minor: "1130"};
  const olderDebit = {...debit, id: olderDebitID, change_id: olderDebitID, amount_minor: "100"};
  const expected: AdminOperationInput = {
    domain: "POLICY", action: "RECONCILE_AD_CASH_ADJUSTMENT", target_id: receiptID,
    reason: "Match the finalized adjustment and settled debit",
    payload: {publisher_adjustment_reference: "ADMOB:Adjustment-42", bank_debit_reference: "bank:Debit-37"},
  };
  const proposals: {input: AdminOperationInput; csrf: string | undefined; correlation: string}[] = [];
  const history: string[] = [];
  const unexpected: string[] = [];
  let pending: AdminOperationChange | undefined;
  await page.route("**/admin/api/**", async route => {
    const request = route.request();
    const url = new URL(request.url());
    const method = request.method();
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/split-credit-settlements")return send({configured:false,items:[]});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/zero-cash-settlements")return send({configured:false,items:[]});
    if (method === "GET" && url.pathname === "/admin/api/v1/session") return send(session);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising") return send(advertisingWorkspace);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/cash-receipts" && !url.search) {
      return send({configured: true, adjustments_configured: true,
        items: [{...receipt, adjusted_amount_minor: "1230", net_amount_minor: "900719925474098071"}]});
    }
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/cash-adjustments") {
      history.push(url.search);
      if (url.search === `?original_change_id=${receiptID}`) return send({items: [debit], next_before_change_id: debitID});
      if (url.search === `?original_change_id=${receiptID}&before_change_id=${debitID}`) return send({items: [olderDebit]});
    }
    if (method === "POST" && url.pathname === "/admin/api/v1/operations" && !url.search) {
      const input = request.postDataJSON() as AdminOperationInput;
      const correlation = request.headers()["x-correlation-id"] ?? "";
      proposals.push({input, csrf: request.headers()["x-csrf-token"], correlation});
      pending = {
        id: pendingID, revision: 1, tenant_id: "tenant-synthetic-001", country: session.selected_country,
        command: {...input, correlation_id: correlation, payload: {...input.payload, binding_sha256: "c".repeat(64)}},
        risk: "HIGH", status: "PENDING_APPROVAL", requested_by: session.subject_id, created_at: recordedAt, updated_at: recordedAt,
      };
      if (proposals.length === 1) return send({...pending, command: {...pending.command, payload: input.payload}}, 201);
      return send(pending, 201);
    }
    if (method === "GET" && url.pathname === "/admin/api/v1/operations") {
      return send({changes: pending ? [pending, {...pending, id: otherPendingID, requested_by: "another-admin"}] : []});
    }
    unexpected.push(`${method} ${url.pathname}${url.search}`);
    return send({error: {code: "NOT_FOUND", message: "No browser fixture", correlation_id: "synthetic-unexpected", retryable: false}}, 404);
  });

  await page.goto("/advertising");
  const cash = page.getByRole("region", {name: "Reconciled cash receipts"});
  const receiptTable = cash.getByRole("table", {name: "Reconciled advertising cash receipts"});
  await expect(receiptTable.getByRole("cell", {name: "INR 9,007,199,254,740,993.01", exact: true})).toBeVisible();
  await expect(receiptTable.getByRole("cell", {name: "INR 12.30", exact: true})).toBeVisible();
  await expect(receiptTable.getByRole("cell", {name: "INR 9,007,199,254,740,980.71", exact: true})).toBeVisible();
  expect(history).toEqual([]);
  await receiptTable.getByRole("button", {name: "View debit history"}).click();
  const section = cash.getByRole("region", {name: "Cash debit adjustments"});
  await expect(section.getByRole("heading", {name: "Cash debit adjustments"})).toBeFocused();
  const debitTable = section.getByRole("table", {name: "Reconciled advertising cash debits"});
  await expect(debitTable.getByRole("rowheader", {name: debitID})).toBeVisible();
  await expect(debitTable.getByRole("cell", {name: "INR 11.30", exact: true})).toBeVisible();
  await section.getByRole("button", {name: "Older cash debits"}).click();
  await expect(debitTable.getByRole("rowheader", {name: olderDebitID})).toBeVisible();
  expect([...new Set(history)]).toEqual([`?original_change_id=${receiptID}`, `?original_change_id=${receiptID}&before_change_id=${debitID}`]);

  const form = section.getByRole("form", {name: "Request advertising cash debit adjustment"});
  const bank = form.getByLabel("Bank debit reference");
  await form.getByLabel("Publisher adjustment reference").fill("ADMOB:Adjustment-42");
  await form.getByLabel("Approval reason").fill(expected.reason);
  await bank.fill("Invalid bank debit reference");
  await form.getByRole("button", {name: "Request cash debit approval"}).click();
  await expect(form.getByRole("alert")).toContainText("Enter both exact reference IDs");
  expect(proposals).toHaveLength(0);
  await bank.fill("bank:Debit-37");
  await form.getByRole("button", {name: "Request cash debit approval"}).click();
  await expect(form.getByRole("alert")).toContainText("The response could not be matched");
  await expect(bank).toBeDisabled();
  await expect(receiptTable.getByRole("button", {name: "Hide debit history"})).toBeDisabled();
  await form.getByRole("button", {name: "Retry original cash debit request"}).click();
  await expect(form.getByRole("status")).toContainText("Cash debit adjustment requested. A different authorized administrator must approve it.");
  expect(proposals).toEqual([
    {input: expected, csrf: session.csrf_token, correlation: expect.stringMatching(/^admin-web-[a-f0-9-]{36}$/)}, proposals[0],
  ]);
  await expect(debitTable.getByRole("row")).toHaveCount(2);
  await expect(receiptTable.getByRole("cell", {name: "INR 9,007,199,254,740,980.71", exact: true})).toBeVisible();
  const results = await new AxeBuilder({page}).analyze();
  expect(results.violations.filter(violation => ["serious", "critical"].includes(violation.impact ?? ""))).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);

  await form.getByRole("link", {name: "Review privileged operations"}).click();
  const changes = page.getByRole("row").filter({hasText: "Reconcile advertising cash debit adjustment"});
  const own = changes.filter({hasText: session.subject_id});
  await expect(own.getByText("Pending Approval", {exact: true})).toBeVisible();
  await expect(own.getByText("Awaiting another administrator", {exact: true})).toBeVisible();
  await expect(own.getByRole("button", {name: "Approve", exact: true})).toHaveCount(0);
  const independent = changes.filter({hasText: "another-admin"});
  await independent.getByText("Review", {exact: true}).click();
  await expect(independent.getByText("ADMOB:Adjustment-42", {exact: true})).toBeVisible();
  await expect(independent.getByText("bank:Debit-37", {exact: true})).toBeVisible();
  await expect(independent.getByRole("button", {name: "Approve", exact: true})).toBeEnabled();
  expect(unexpected).toEqual([]);
});

test("recorded debit history remains readable when new adjustment proposals are disabled", async ({page}) => {
  const unexpected: string[] = [];
  await page.route("**/admin/api/**", async route => {
    const request = route.request();
    const url = new URL(request.url());
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/split-credit-settlements")return send({configured:false,items:[]});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/zero-cash-settlements")return send({configured:false,items:[]});
    if (request.method() === "GET") {
      switch (url.pathname + url.search) {
        case "/admin/api/v1/session": return send(session);
        case "/admin/api/v1/advertising": return send(advertisingWorkspace);
        case "/admin/api/v1/advertising/cash-receipts": return send({configured: false, adjustments_configured: false,
          items: [{...receipt, adjusted_amount_minor: "0", net_amount_minor: receipt.amount_minor}]});
        case `/admin/api/v1/advertising/cash-adjustments?original_change_id=${receiptID}`: return send({items: []});
      }
    }
    unexpected.push(`${request.method()} ${url.pathname}${url.search}`);
    return send({}, 404);
  });
  await page.goto("/advertising");
  await page.getByRole("button", {name: "View debit history"}).click();
  const history = page.getByRole("region", {name: "Cash debit adjustments"});
  await expect(history.getByText("No reconciled cash debits on this page.")).toBeVisible();
  await expect(history.getByText("New cash debit requests are unavailable in this country.")).toBeVisible();
  await expect(history.getByRole("form")).toHaveCount(0);
  expect(unexpected).toEqual([]);
});

test("India split-credit settlements show actual credits and require independent approval", async ({page}, testInfo) => {
  let activeSession = session;
  let pending: AdminOperationChange | undefined;
  const proposals: {input: AdminOperationInput; correlation: string}[] = [], decisions: unknown[] = [], unexpected: string[] = [];
  const historyID = "d".repeat(64);
  await page.route("**/admin/api/**", async route => {
    const request = route.request(), url = new URL(request.url()), method = request.method();
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if(request.method()==="GET"&&url.pathname==="/admin/api/v1/advertising/split-credit-settlements")return send({configured:true,items:[{id:receiptID,change_id:receiptID,kind:"SPLIT_CREDIT_SETTLEMENT",provider:"ADMOB",currency:"INR",cash_amount_minor:"70000",gross_amount_minor:"120000",remaining_amount_minor:"120000",credit_count:2,finalized_at:receipt.finalized_at,confirmed_at:receipt.settled_at,recorded_at:recordedAt}]});
    if(method==="GET"&&url.pathname==="/admin/api/v1/advertising/zero-cash-settlements")return send({configured:false,items:[]});
    if(method==="GET"&&url.pathname==="/admin/api/v1/advertising/split-bank-credits")return send({items:[{id:"1".repeat(64),settlement_change_id:receiptID,currency:"INR",amount_minor:"40000",settled_at:receipt.settled_at},{id:"2".repeat(64),settlement_change_id:receiptID,currency:"INR",amount_minor:"30000",settled_at:receipt.settled_at}]});
    if (method === "GET" && url.pathname === "/admin/api/v1/session") return send(activeSession);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising") return send(advertisingWorkspace);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/cash-receipts") {
      return send({configured:false,items:[]});
    }
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/cash-netting-history" && url.searchParams.get("receipt_change_id") === receiptID) {
      if (url.searchParams.get("direction") === "OUTGOING") return send({items: []});
      return send({items: [{id: historyID, netting_change_id: receiptID, original_change_id: pendingID, currency: "INR", amount_minor: "50000",settlement_kind:"SPLIT_CREDIT_SETTLEMENT",
        finalized_at: "2026-11-03T12:30:00Z", recorded_at: recordedAt}]});
    }
    if (method === "POST" && url.pathname === "/admin/api/v1/operations") {
      const input = request.postDataJSON() as AdminOperationInput, correlation = request.headers()["x-correlation-id"] ?? "";
      proposals.push({input, correlation});
      expect(request.headers()["x-csrf-token"]).toBe(session.csrf_token);
      pending = {id: pendingID, revision: 1, tenant_id: "tenant-synthetic-001", country: "IN", requested_by: session.subject_id,
        command: {...input, correlation_id: correlation, payload: {...input.payload, binding_sha256: "e".repeat(64)}},
        risk: "HIGH", status: "PENDING_APPROVAL", created_at: recordedAt, updated_at: recordedAt};
      return proposals.length === 1 ? route.abort("failed") : send(pending, 201);
    }
    if (method === "GET" && url.pathname === "/admin/api/v1/operations") return send({changes: pending ? [pending] : []});
    if (method === "POST" && url.pathname === `/admin/api/v1/operations/${pendingID}/approve` && pending) {
      decisions.push(request.postDataJSON()); pending = {...pending, revision: 2, status: "EXECUTED"}; return send(pending);
    }
    unexpected.push(`${method} ${url.pathname}${url.search}`); return send({}, 404);
  });
  await page.goto("/advertising");
  await page.getByRole("button",{name:"View actual bank credits"}).click();
  const credits=page.getByRole("region",{name:"Actual bank credits"});
  await expect(credits.getByText("INR 400.00")).toBeVisible();await expect(credits.getByText("INR 300.00")).toBeVisible();
  await expect(credits.locator("time").first()).toContainText("18:00:00 IST");
  expect(await page.evaluate(()=>document.documentElement.scrollWidth>window.innerWidth)).toBe(false);
  await page.getByRole("region",{name:"Split-credit advertising settlements"}).screenshot({path:testInfo.outputPath("india-split-actual-credits.png")});
  await page.getByRole("button", {name: "View split-settlement recoveries"}).click();
  const history = page.getByRole("region", {name: "Netting history"});
  await expect(history.getByText("INR 500.00")).toBeVisible();
  await expect(history.locator("time").first()).toContainText("18:00:00 IST");
  await history.getByLabel("History view").selectOption("OUTGOING");
  await expect(history.getByText("No recorded corrections in this history view.")).toBeVisible();
  await history.getByLabel("History view").selectOption("INCOMING");
  await expect(history.getByText("INR 500.00")).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);
  const results = await new AxeBuilder({page}).analyze();
  expect(results.violations.filter(v => ["serious", "critical"].includes(v.impact ?? ""))).toEqual([]);
  const settlement=page.getByRole("region",{name:"Split-credit advertising settlements"});
  await expect(settlement.getByText("INR 700.00",{exact:true})).toBeVisible();
  await expect(settlement.getByText("2 verified bank credits",{exact:true}).first()).toBeVisible();
  await expect(page.getByRole("region",{name:"Reconciled cash receipts"}).getByRole("table")).toHaveCount(0);
  await settlement.screenshot({path:testInfo.outputPath("india-split-credit-settlement.png")});
  const form = page.getByRole("form", {name: "Request split-credit advertising settlement"});
  await form.getByLabel("Split publisher remittance reference").fill("publisher:net-001");
  await form.getByLabel("Complete bank-credit confirmation reference").fill("bank:net-001");
  await form.getByLabel("Approval reason").fill("Review the independently confirmed net deposit");
  await form.getByRole("button", {name: "Request split-credit approval"}).click();
  await expect(form.getByRole("alert")).toContainText("could not be confirmed");
  await expect(form.getByLabel("Complete bank-credit confirmation reference")).toBeDisabled();
  await page.getByRole("button", {name: "Retry original split-credit settlement request"}).click();
  await expect(form.getByRole("status")).toContainText("A different authorized administrator must approve it.");
  expect(proposals).toHaveLength(2); expect(proposals[1]).toEqual(proposals[0]);
  expect(proposals[0]?.input.payload).toEqual({publisher_remittance_reference: "publisher:net-001", account_confirmation_reference: "bank:net-001"});
  expect(proposals[0]?.input.action).toBe("RECONCILE_AD_SPLIT_CREDIT_SETTLEMENT");
  await form.getByRole("link", {name: "Review privileged operations"}).click();
  await expect(page.getByText("Awaiting another administrator")).toBeVisible();
  activeSession = {...session, subject_id: "independent-netting-approver"};
  await page.goto("/operations");
  await page.getByText("Review", {exact: true}).click();
  await expect(page.getByText("publisher:net-001", {exact: true})).toBeVisible();
  await page.getByRole("button", {name: "Approve", exact: true}).click();
  await expect(page.getByText("Executed", {exact: true})).toBeVisible();
  expect(decisions).toEqual([{expected_revision: 1}]); expect(unexpected).toEqual([]);
});

test("India physical split-credit debits preserve exact retry and independent approval", async ({page}, testInfo) => {
  let activeSession = session, enabled = false;
  let pending: AdminOperationChange | undefined;
  const proposals: {input: AdminOperationInput; correlation: string}[] = [], decisions: unknown[] = [], unexpected: string[] = [];
  const originalCreditID = "1".repeat(64), historicDebitID = `change-${"c".repeat(64)}`;
  await page.route("**/admin/api/**", async route => {
    const request = route.request(), url = new URL(request.url()), method = request.method();
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if (method === "GET" && url.pathname === "/admin/api/v1/session") return send(activeSession);
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising") return send(advertisingWorkspace);
    if (method === "GET" && ["/admin/api/v1/advertising/cash-receipts", "/admin/api/v1/advertising/zero-cash-settlements"].includes(url.pathname)) return send({configured: false, items: []});
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/split-credit-settlements") return send({configured: false, items: [{id: receiptID, change_id: receiptID, kind: "SPLIT_CREDIT_SETTLEMENT", provider: "ADMOB", currency: "INR", cash_amount_minor: "70000", gross_amount_minor: "120000", remaining_amount_minor: pending?.status === "EXECUTED" ? "100000" : "110000", credit_count: 2, finalized_at: receipt.finalized_at, confirmed_at: receipt.settled_at, recorded_at: recordedAt}]});
    if (method === "GET" && url.pathname === "/admin/api/v1/advertising/split-credit-debits" && url.searchParams.get("original_change_id") === receiptID) {
      const item = {id: historicDebitID, change_id: historicDebitID, original_change_id: receiptID, original_credit_id: originalCreditID, kind: "SPLIT_CREDIT_DEBIT", provider: "ADMOB", currency: "INR", amount_minor: "10000", finalized_at: "2026-11-05T09:30:00Z", settled_at: "2026-11-05T10:30:00Z", recorded_at: recordedAt};
      return send({configured: enabled, items: pending?.status === "EXECUTED" ? [{...item, id: pendingID, change_id: pendingID}, item] : [item]});
    }
    if (method === "POST" && url.pathname === "/admin/api/v1/operations") {
      const input = request.postDataJSON() as AdminOperationInput, correlation = request.headers()["x-correlation-id"] ?? "";
      proposals.push({input, correlation});
      expect(request.headers()["x-csrf-token"]).toBe(session.csrf_token);
      pending = {id: pendingID, revision: 1, tenant_id: "tenant-synthetic-001", country: "IN", requested_by: session.subject_id, command: {...input, correlation_id: correlation, payload: {...input.payload, binding_sha256: "e".repeat(64)}}, risk: "HIGH", status: "PENDING_APPROVAL", created_at: recordedAt, updated_at: recordedAt};
      return proposals.length === 1 ? route.abort("failed") : send(pending, 201);
    }
    if (method === "GET" && url.pathname === "/admin/api/v1/operations") return send({changes: pending ? [pending] : []});
    if (method === "POST" && url.pathname === `/admin/api/v1/operations/${pendingID}/approve` && pending) {
      decisions.push(request.postDataJSON()); pending = {...pending, revision: 2, status: "EXECUTED"}; return send(pending);
    }
    unexpected.push(`${method} ${url.pathname}${url.search}`); return send({}, 404);
  });
  await page.goto("/advertising");
  await page.getByRole("button", {name: "View physical debit corrections"}).click();
  const history = page.getByRole("region", {name: "Physical split-credit debit corrections"});
  await expect(history.getByText("INR 100.00", {exact: true})).toBeVisible();
  await expect(history.getByText(originalCreditID, {exact: true})).toBeVisible();
  await expect(history.locator("time").nth(1)).toContainText("16:00:00 IST");
  await expect(page.getByRole("form", {name: "Request split-credit advertising debit"})).toHaveCount(0);
  enabled = true;
  await history.getByRole("button", {name: "Refresh physical debit corrections"}).click();
  const form = page.getByRole("form", {name: "Request split-credit advertising debit"});
  await expect(form).toBeVisible();
  await expect(page.getByRole("form", {name: "Request split-credit advertising settlement"})).toHaveCount(0);
  const results = await new AxeBuilder({page}).analyze();
  expect(results.violations.filter(v => ["serious", "critical"].includes(v.impact ?? ""))).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);
  await history.screenshot({path: testInfo.outputPath("india-physical-split-credit-debit.png")});
  await form.getByLabel("Publisher adjustment reference").fill("publisher:physical-correction-001");
  await form.getByLabel("Bank debit reference").fill("bank:physical-debit-001");
  await form.getByLabel("Approval reason").fill("Verify the settled physical debit against its actual original credit");
  await form.getByRole("button", {name: "Request split-credit debit approval"}).click();
  await expect(form.getByRole("alert")).toContainText("could not be confirmed");
  await expect(page.getByRole("button", {name: "View actual bank credits"})).toBeDisabled();
  await expect(form.getByLabel("Bank debit reference")).toBeDisabled();
  await form.getByRole("button", {name: "Retry original split-credit debit request"}).click();
  await expect(form.getByRole("status")).toContainText("A different authorized administrator must approve it.");
  expect(proposals).toHaveLength(2); expect(proposals[1]).toEqual(proposals[0]);
  expect(proposals[0]?.input).toEqual({domain: "POLICY", action: "RECONCILE_AD_SPLIT_CREDIT_DEBIT", target_id: receiptID, reason: "Verify the settled physical debit against its actual original credit", payload: {publisher_adjustment_reference: "publisher:physical-correction-001", bank_debit_reference: "bank:physical-debit-001"}});
  await form.getByRole("link", {name: "Review privileged operations"}).click();
  await expect(page.getByText("Awaiting another administrator")).toBeVisible();
  activeSession = {...session, subject_id: "independent-physical-debit-approver"};
  await page.goto("/operations");
  await page.getByText("Review", {exact: true}).click();
  await expect(page.getByText("publisher:physical-correction-001", {exact: true})).toBeVisible();
  await expect(page.getByText("bank:physical-debit-001", {exact: true})).toBeVisible();
  await page.getByRole("button", {name: "Approve", exact: true}).click();
  await expect(page.getByText("Executed", {exact: true})).toBeVisible();
  expect(decisions).toEqual([{expected_revision: 1}]); expect(unexpected).toEqual([]);
});
