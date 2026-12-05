import AxeBuilder from "@axe-core/playwright";
import {expect, test} from "@playwright/test";

import type {AdminOperationChange, AdminOperationInput, AdminSession} from "../src/api/client";
import {adminSession} from "../src/test/fixtures";

const proposalID = "29c23128-53b4-49be-9e6c-96683f4de86a";
const vendorID = "2125d1bb-8a27-49c0-8c84-3406a421cdae";
const privateSessionID = "52fe36d1-6de6-4c0a-a88d-b529c3c00a91";
const changeID = `change-${"b".repeat(64)}`;
const stamp = "2026-11-06T07:00:00Z";
const queuePath = "/admin/api/v1/vendor-bank-replacement-requests";
const proposalPath = `${queuePath}/${proposalID}`;
const proposal = {
  id: proposalID, vendor_id: vendorID, expected_application_revision: 7, current_application_revision: 7,
  status: "PENDING_APPROVAL", candidate_last4: "0321", current_last4: "9876", created_at: stamp, updated_at: stamp,
  verification_session_id: privateSessionID, raw_bank_account: "123456789876",
};
const session: AdminSession = {
  ...adminSession, allowed_countries: ["IN", "NG"], policy_revision: 1,
  capabilities: ["admin.shell.read", "admin.policy.manage", "admin.operations.read"],
  permissions: ["PARTNER_HUB", "INTEGRATION_HUB"].flatMap(section => ["READ", "PUBLISH"].map(action => ({section, action, allowed: true}))),
  navigation: [
    {id: "participants", label: "Participants", path: "/participants", capability: "admin.policy.manage"},
    {id: "operations", label: "Operations", path: "/operations", capability: "admin.operations.read"},
  ],
};
const input: AdminOperationInput = {
  domain: "POLICY", action: "REPLACE_VENDOR_BANK_DESTINATION", target_id: vendorID,
  reason: "Reviewed the masked destination and exact vendor proposal",
  payload: {expected_application_revision: 7, proposal_id: proposalID},
};

function pending(correlation: string, requester: string): AdminOperationChange {
  return {id: changeID, revision: 2, tenant_id: "tenant-fixture", country: "IN", command: {...input, correlation_id: correlation},
    risk: "HIGH", status: "PENDING_APPROVAL", requested_by: requester, created_at: stamp, updated_at: stamp};
}

test.use({serviceWorkers: "block"});

test("masked vendor bank proposal submits an unchanged command after a lost acknowledgment", async ({page}) => {
  const submissions: {body: unknown; csrf: string | undefined; correlation: string}[] = [];
  const unexpected: string[] = [];
  let registered: AdminOperationChange | undefined;
  await page.route("**/admin/api/**", route => {
    const request = route.request(), url = new URL(request.url()), method = request.method();
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if (method === "GET" && url.pathname === "/admin/api/v1/session") return send(session);
    if (method === "GET" && url.pathname === "/admin/api/v1/participants") return send({country: "IN", roles: [], statuses: [], items: [], snapshot_at: stamp});
    if (method === "GET" && url.pathname === queuePath && url.search === "?limit=20") return send({}, 404);
    if (method === "GET" && url.pathname === proposalPath && !url.search) return send(proposal);
    if (method === "GET" && url.pathname === "/admin/api/v1/operations") return send({changes: registered ? [registered] : []});
    if (method === "POST" && url.pathname === "/admin/api/v1/operations" && !url.search) {
      const correlation = request.headers()["x-correlation-id"] ?? "";
      submissions.push({body: request.postDataJSON() as unknown, csrf: request.headers()["x-csrf-token"], correlation});
      registered = pending(correlation, session.subject_id);
      if (submissions.length === 1) return route.abort("failed");
      return send(registered, 201);
    }
    unexpected.push(`${method} ${url.pathname}${url.search}`);
    return send({}, 404);
  });

  await page.goto("/participants");
  await page.getByRole("link", {name: "Review vendor bank replacements"}).click();
  await expect(page.getByText(/The pending queue is unavailable/)).toBeVisible();
  await page.getByLabel("Proposal ID").fill(proposalID);
  await page.getByRole("button", {name: "Preview proposal"}).click();
  const preview = page.getByRole("region", {name: "Masked proposal review"});
  await expect(preview.getByText("Ending in 0321")).toBeVisible();
  await expect(preview.getByText("Ending in 9876")).toBeVisible();
  await expect(preview.getByText("Bank account at submission")).toBeVisible();
  await expect(preview.getByText("Expected application revision")).toBeVisible();
  await expect(page.getByText(privateSessionID)).toHaveCount(0);
  await expect(page.getByText(proposal.raw_bank_account)).toHaveCount(0);
  await expect(page).toHaveURL(/\/vendor-bank-replacements$/);
  await expect(page.getByLabel("Proposal ID")).toHaveValue("");
  const axe = await new AxeBuilder({page}).analyze();
  expect(axe.violations.filter(violation => ["serious", "critical"].includes(violation.impact ?? ""))).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);

  const request = page.getByRole("form", {name: "Request vendor bank replacement approval"});
  await request.getByLabel("Approval reason").fill(input.reason);
  await request.getByRole("button", {name: "Request independent approval"}).click();
  await expect(page.getByRole("alert")).toContainText("confirm the masked destination and revision");
  expect(submissions).toHaveLength(0);
  await request.getByRole("checkbox").check();
  await request.getByRole("button", {name: "Request independent approval"}).click();
  await expect(page.getByRole("alert")).toContainText("The request outcome could not be confirmed");
  await expect(request.getByLabel("Approval reason")).toBeDisabled();
  await request.getByRole("button", {name: "Retry original replacement request"}).click();
  await expect(page.getByRole("status")).toContainText("A different authorized administrator must approve it.");
  expect(submissions).toHaveLength(2);
  expect(submissions[0]).toEqual({body: input, csrf: session.csrf_token, correlation: expect.stringMatching(/^admin-web-[0-9a-f-]{36}$/)});
  expect(submissions[1]).toEqual(submissions[0]);

  await page.getByRole("link", {name: "Review privileged operations"}).click();
  const row = page.getByRole("row").filter({hasText: "Replace vendor bank destination"});
  await expect(row.getByText("Awaiting another administrator")).toBeVisible();
  await expect(row.getByRole("button", {name: "Approve replacement"})).toHaveCount(0);
  await page.getByLabel("Domain").selectOption("POLICY");
  await expect(page.getByLabel("Action").getByRole("option", {name: /bank/i})).toHaveCount(0);
  expect(unexpected).toEqual([]);
});

test("the pending queue pages by cursor and uses authoritative masked detail on selection", async ({page}) => {
  const secondID = "106b882f-45cf-43df-a048-782a8667b5df";
  const second = {...proposal, id: secondID, candidate_last4: "6123"};
  const queueReads: string[] = [], detailReads: string[] = [], unexpected: string[] = [];
  await page.route("**/admin/api/**", route => {
    const request = route.request(), url = new URL(request.url()), method = request.method();
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if (method === "GET" && url.pathname === "/admin/api/v1/session") return send(session);
    if (method === "GET" && url.pathname === queuePath && url.searchParams.get("limit") === "20") {
      const cursor = url.searchParams.get("cursor") ?? "";
      queueReads.push(cursor);
      if (!cursor) return send({items: [proposal], next_cursor: proposalID});
      if (cursor === proposalID) return send({items: [second]});
    }
    if (method === "GET" && url.pathname === `${queuePath}/${secondID}` && !url.search) {
      detailReads.push(secondID);
      return send({...second, status: "CANCELLED"});
    }
    unexpected.push(`${method} ${url.pathname}${url.search}`);
    return send({}, 404);
  });

  await page.goto("/vendor-bank-replacements");
  const queue = page.getByRole("region", {name: "Pending replacement proposals"});
  await expect(queue.getByText("Ending in 0321")).toBeVisible();
  await expect(queue.getByRole("button", {name: "Previous proposals"})).toBeDisabled();
  await queue.getByRole("button", {name: "Next proposals"}).click();
  await expect(queue.getByText("Ending in 6123")).toBeVisible();
  await expect(queue.getByRole("button", {name: "Next proposals"})).toBeDisabled();
  await queue.getByRole("button", {name: `Review proposal ${secondID}`}).click();
  const preview = page.getByRole("region", {name: "Masked proposal review"});
  await expect(preview.getByText("Cancelled", {exact: true})).toBeVisible();
  await expect(preview.getByRole("heading", {name: "Masked proposal review"})).toBeFocused();
  await expect(page.getByRole("button", {name: "Request independent approval"})).toHaveCount(0);
  await expect(page.getByText(privateSessionID)).toHaveCount(0);
  await expect(page).toHaveURL(/\/vendor-bank-replacements$/);
  await queue.getByRole("button", {name: "Previous proposals"}).click();
  await expect(queue.getByText("Ending in 0321")).toBeVisible();
  expect([...new Set(queueReads)]).toEqual(["", proposalID]);
  expect(detailReads).toEqual([secondID]);
  expect(unexpected).toEqual([]);
});

test("independent approval rechecks the bank proposal and sends the exact change revision", async ({page}) => {
  const approvals: {body: unknown; csrf: string | undefined; proposalReads: number}[] = [];
  const change = pending("admin-web-originating-command", "other-admin");
  let proposalReads = 0;
  let currentRevision = 7;
  let registered = change;
  await page.route("**/admin/api/**", route => {
    const request = route.request(), url = new URL(request.url()), method = request.method();
    const send = (body: unknown, status = 200) => route.fulfill({status, contentType: "application/json", body: JSON.stringify(body)});
    if (method === "GET" && url.pathname === "/admin/api/v1/session") return send(session);
    if (method === "GET" && url.pathname === "/admin/api/v1/operations") return send({changes: [registered]});
    if (method === "GET" && url.pathname === proposalPath && !url.search) {
      proposalReads++;
      return send({...proposal, current_application_revision: currentRevision});
    }
    if (method === "POST" && url.pathname === `/admin/api/v1/operations/${changeID}/approve`) {
      approvals.push({body: request.postDataJSON() as unknown, csrf: request.headers()["x-csrf-token"], proposalReads});
      registered = {...change, revision: 3, status: "EXECUTED", approved_by: session.subject_id};
      return send(registered);
    }
    return send({}, 404);
  });

  await page.goto("/operations");
  const row = page.getByRole("row").filter({hasText: "Replace vendor bank destination"});
  await row.getByText("Review bank replacement").click();
  await expect(row.getByText("Ending in 0321")).toBeVisible();
  await expect(row.getByText("Current application revision")).toBeVisible();
  const approve = row.getByRole("button", {name: "Approve replacement"});
  await expect(approve).toBeEnabled();
  const readsBeforeStaleDecision = proposalReads;
  currentRevision = 8;
  await approve.click();
  await expect(row.getByRole("alert")).toContainText("The proposal changed.");
  await expect(approve).toBeDisabled();
  expect(proposalReads).toBeGreaterThan(readsBeforeStaleDecision);
  expect(approvals).toHaveLength(0);

  currentRevision = 7;
  await row.getByRole("button", {name: "Refresh masked review"}).click();
  await expect(approve).toBeEnabled();
  const readsBeforeApproval = proposalReads;
  await approve.click();
  await expect(row.getByText("Executed", {exact: true})).toBeVisible();
  expect(approvals).toHaveLength(1);
  expect(approvals[0]).toMatchObject({body: {expected_revision: 2}, csrf: session.csrf_token});
  expect(approvals[0]?.proposalReads).toBeGreaterThan(readsBeforeApproval);
});
