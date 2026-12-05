import AxeBuilder from "@axe-core/playwright";
import {expect, test, type Page} from "@playwright/test";

import type {AdminOperationChange, AdminOperationInput, AdminSession} from "../src/api/client";
import type {ErasureJurisdiction, ErasurePreview, ErasureWorkspace, MediaVersionNamespace, MediaVersionStorage} from "../src/api/data-erasure";
import {adminSession} from "../src/test/fixtures";

const registryPath = "/admin/api/v1/policies/data-erasure";
const pagePath = "/data-erasure";
const observedAt = "2026-11-05T12:00:00Z";
const countrySubject = "synthetic-country-account-42";
const globalSubject = "synthetic-global-account-37";
const policyEvidence = "10000000-0000-4000-8000-000000000001";
const boundPhotoAction = "ERASE_BOUND_DELIVERY_PHOTO_VERSIONS";
const boundPhotoChangeID = `change-${"e".repeat(64)}`;
const photoAction = "RESERVE_UNUSED_DELIVERY_PHOTO_TOMBSTONE";
const photoChangeID = `change-${"d".repeat(64)}`;
const operationsPath = "/admin/api/v1/operations";
const savedAddressAction = "ERASE_SAVED_ADDRESSES";
const privateMediaAction = "ERASE_PRIVATE_MEDIA_VERSIONS";
const unusedSignatureAction = "ERASE_UNUSED_DELIVERY_SIGNATURE_VERSIONS";
const boundSignatureAction = "ERASE_BOUND_DELIVERY_SIGNATURE_VERSIONS";
const boundSignatureChangeID = `change-${"b".repeat(64)}`;
const signatureRecoveryAction = "RECOVER_BOUND_DELIVERY_SIGNATURE_VERSIONS";
const signatureRecoveryChangeID = `change-${"c".repeat(64)}`;
const photoRecoveryAction = "RECOVER_BOUND_DELIVERY_PHOTO_VERSIONS";
const photoRecoveryChangeID = `change-${"f".repeat(64)}`;
type CountryRetention = "off" | "retain" | "missing" | "erase";

function workspace(scope: ErasureJurisdiction, notifications = false, countryRetention: CountryRetention = "off"): ErasureWorkspace {
  const global = scope === "GLOBAL";
  const countryEnabled = !global && countryRetention !== "off";
  const catalogFingerprint = "a".repeat(64);
  const fields: ErasureWorkspace["fields"] = [{
    id: global ? "identity.profile" : "identity.session_history", owner: "identity",
    physical_scope: global ? "TENANT_ACCOUNT_GLOBAL" : "TENANT_COUNTRY",
    classification: "RESTRICTED_IDENTITY", required_checks: ["ACCOUNT_DELETION"], authority_protected: true,
  }];
  if (!global) fields.push({
    id: "media.private_assets", owner: "media", physical_scope: "TENANT_COUNTRY",
    classification: "RESTRICTED_PRIVATE_MEDIA", required_checks: ["OBJECT_VERSIONS", "HOLD"], authority_protected: !countryEnabled,
  });
  if (countryEnabled) fields.push({
    id: "transaction.saved_addresses", owner: "transaction", physical_scope: "TENANT_COUNTRY",
    classification: "CONFIDENTIAL_LOCATION", required_checks: ["OPEN_ORDERS", "BOOKING_EVIDENCE", "HOLD"], authority_protected: false,
  });
  if (global && notifications) fields.push({
    id: "notification.preferences", owner: "notification", physical_scope: "TENANT_ACCOUNT_GLOBAL",
    classification: "CONFIDENTIAL_ACCOUNT", required_checks: ["ACCOUNT_DELETION", "HOLD"], authority_protected: false,
  });
  return {
    jurisdiction: scope, catalog_version: 1, catalog_fingerprint: catalogFingerprint, fields,
    revision: 2, policy_active: true, evidence_reference_current: true, execution_enabled: false,
    notification_preference_erasure_enabled: global && notifications,
    saved_address_erasure_enabled: countryEnabled,
    private_media_erasure_enabled: countryEnabled,
    policy: {catalog_fingerprint: catalogFingerprint, evidence_id: policyEvidence,
      rules: fields.map(field => {
        const retainedDays = field.id === "transaction.saved_addresses" ? 30 : field.id === "media.private_assets" ? 90 : undefined;
        const common = {field_id: field.id, trigger: "EFFECTIVE_ACCOUNT_DELETION" as const};
        if (countryEnabled && retainedDays !== undefined) {
          if (countryRetention === "erase") return {...common, decision: "ERASE", retention_days: retainedDays};
          return {...common, decision: countryRetention === "retain" ? "RETAIN" : "ERASE"};
        }
        return {...common, decision: field.id === "notification.preferences" ? "ERASE" : "REVIEW"};
      })},
  };
}

function preview(scope: ErasureJurisdiction, versionStorage?: MediaVersionStorage, versionNamespace?: MediaVersionNamespace): ErasurePreview {
  const registered = workspace(scope);
  const global = scope === "GLOBAL";
  return {
    ...registered, checked_at: observedAt, source_facts: "PARTIAL",
    findings: registered.fields.map(field => ({field_id: field.id, decision: "HELD", reason: "ACTIVE_HOLD"})),
    identity_source_assessment: {state: "OBSERVED", facts: {
      jurisdiction: scope, observed_at: observedAt,
      deletion_lifecycle: {state: "EFFECTIVE", effective_at: observedAt},
      fields: [{field_id: global ? "identity.profile" : "identity.session_history", present: true,
        blockers: global ? [] : ["UNREVOKED_UNEXPIRED_SESSIONS"]}],
    }},
    ...(global ? {} : {media_source_assessment: {state: "OBSERVED", facts: {
      jurisdiction: scope, observed_at: observedAt,
      inventory: {asset_rows: 12, pending_upload: 1, pending_scan: 1, ready: 6, rejected: 1, expired: 1,
        tombstoned: 2, cleanup_pending: 3, resource_bound: 5, truncated: true},
      storage: {sampled_rows: 4, present: 2, missing_current: 1, unverified: 1, active_retention: 1,
        elapsed_retention: 1, retention_unverified: 2, legal_hold_on: 1, legal_hold_off: 1, legal_hold_unverified: 2},
      version_storage: versionStorage, version_namespace: versionNamespace,
    }}}),
  };
}

type Scenario = "ready" | "stale" | "denied" | "disabled" | "notification" | "scoped" | "photo";
type PreviewInput = {jurisdiction: ErasureJurisdiction; subject_id: string};

async function fixture(page: Page, scenario: Scenario = "ready") {
  const scoped = scenario === "scoped";
  const operationFlow = scoped || scenario === "notification" || scenario === "photo";
  const session: AdminSession = {
    ...adminSession,
    selected_country: scoped ? "NG" : "IN",
    allowed_countries: scoped ? ["NG"] : ["IN"],
    capabilities: scoped ? ["admin.shell.read", "admin.policy.manage"] : ["admin.shell.read", "admin.policy.manage", "admin.country.global"],
    permissions: [{section: "PROGRAM_SETUP", action: "READ", allowed: scenario !== "denied"}],
    assurance: {...adminSession.assurance, fresh_auth: scenario !== "stale"},
    navigation: [{id: "workspace", label: "Workspace", path: "/", capability: "admin.shell.read"}],
  };
  if (scenario === "ready" || scenario === "stale" || operationFlow) {
    session.navigation.push({id: "data-erasure", label: "Data erasure", path: pagePath, capability: "admin.policy.manage"});
  }
  if (operationFlow) {
    session.capabilities.push("admin.operations.read");
    session.permissions?.push({section: "PROGRAM_SETUP", action: "PUBLISH", allowed: true});
    session.navigation.push({id: "operations", label: "Operations", path: "/operations", capability: "admin.operations.read"});
  }
  const reads: string[] = [];
  const previews: {path: string; headers: Record<string, string>; input: PreviewInput}[] = [];
  const proposals: {input: AdminOperationInput; csrf: string | undefined; correlation: string}[] = [];
  const approvals: {id: string; input: unknown; csrf: string | undefined}[] = [];
  const jobReads: string[] = [];
  const changes = new Map<string, AdminOperationChange>();
  const state: {countryRetention: CountryRetention; jobStatus: "QUEUED" | "BLOCKED" | "VERIFIED"; unusedSignatureEnabled?: boolean; boundSignatureEnabled?: boolean; signatureRecoveryEnabled?: boolean; unusedPhotoEnabled?: boolean; boundPhotoEnabled?: boolean;
    photoRecoveryEnabled?: boolean; photoRecoveryStatus?: "PREPARED" | "RUNNING" | "BLOCKED";
    versionStorage?: MediaVersionStorage; versionNamespace?: MediaVersionNamespace} = {
    countryRetention: scoped ? "retain" : "off", jobStatus: "QUEUED",
  };
  const unexpected: string[] = [];
  await page.route("**/admin/api/**", async route => {
    const request = route.request();
    const url = new URL(request.url());
    const method = request.method();
    const send = (body: unknown, status = 200) => route.fulfill({status, json: body});
    const missing = {error: {code: "NOT_FOUND", message: "Registry unavailable", correlation_id: "synthetic-erasure", retryable: false}};
    if (method === "GET" && url.pathname === "/admin/api/v1/session" && !url.search) return send(session);
    if (method === "GET" && url.pathname === registryPath) {
      reads.push(url.search);
      if (scenario === "disabled") return send(missing, 404);
      const scope = url.searchParams.get("jurisdiction");
      if (scope === "IN" || scope === "NG" || scope === "GLOBAL") return send({...workspace(scope, scenario === "notification", state.countryRetention),
        unused_delivery_photo_tombstone_enabled: state.unusedPhotoEnabled && scope === "IN",
        bound_delivery_photo_erasure_enabled: state.boundPhotoEnabled && scope === "IN",
        unused_delivery_signature_erasure_enabled: state.unusedSignatureEnabled && scope === session.selected_country,
        bound_delivery_signature_erasure_enabled: state.boundSignatureEnabled && scope === session.selected_country,
        bound_signature_restore_recovery_enabled: state.signatureRecoveryEnabled && scope === session.selected_country,
        bound_photo_restore_recovery_enabled: state.photoRecoveryEnabled && scope === "IN"});
    }
    if (method === "POST" && url.pathname === `${registryPath}/preview`) {
      const input = request.postDataJSON() as PreviewInput;
      previews.push({path: `${url.pathname}${url.search}`, headers: await request.allHeaders(), input});
      return send(preview(input.jurisdiction, state.versionStorage, state.versionNamespace));
    }
    if (operationFlow && url.pathname === operationsPath && !url.search) {
      if (method === "GET") return send({changes: [...changes.values()]});
      if (method === "POST") {
        const input = request.postDataJSON() as AdminOperationInput;
        const correlation = request.headers()["x-correlation-id"] ?? "";
        proposals.push({input, csrf: request.headers()["x-csrf-token"], correlation});
        const pending: AdminOperationChange = {
          id: input.action === photoRecoveryAction ? photoRecoveryChangeID : input.action === boundPhotoAction ? boundPhotoChangeID : input.action === photoAction ? photoChangeID : input.action === boundSignatureAction ? boundSignatureChangeID : input.action === signatureRecoveryAction ? signatureRecoveryChangeID : `change-${input.action.toLowerCase()}`,
          revision: 1, tenant_id: "tenant-erasure-fixture", country: session.selected_country,
          command: {...input, correlation_id: correlation}, risk: "HIGH", status: "PENDING_APPROVAL", requested_by: session.subject_id,
          created_at: observedAt, updated_at: observedAt,
        };
        changes.set(pending.id, pending);
        if (!scoped && proposals.length === 1) return route.abort("failed");
        return send(pending, 201);
      }
    }
    if ((scoped || scenario === "photo") && method === "POST" && url.pathname.startsWith(`${operationsPath}/`) && url.pathname.endsWith("/approve") && !url.search) {
      const id = url.pathname.slice(operationsPath.length + 1, -"/approve".length);
      const change = changes.get(id);
      if (change?.status === "PENDING_APPROVAL" && change.requested_by !== session.subject_id) {
        approvals.push({id, input: request.postDataJSON() as unknown, csrf: request.headers()["x-csrf-token"]});
        const approved: AdminOperationChange = {...change, status: "EXECUTED", revision: 2, approved_by: session.subject_id};
        changes.set(id, approved);
        return send(approved);
      }
    }
    if ((scoped || scenario === "photo") && method === "GET" && !url.search) {
      const jobs = {"bound-photo-jobs":boundPhotoAction,"unused-photo-tombstones": photoAction, "unused-signature-jobs": unusedSignatureAction, "media-jobs": privateMediaAction, "bound-signature-jobs": boundSignatureAction,
        "bound-signature-recoveries": signatureRecoveryAction, "bound-photo-recoveries": photoRecoveryAction};
      for (const [jobPath, action] of Object.entries(jobs)) {
        const prefix = `${registryPath}/${jobPath}/`;
        if (!url.pathname.startsWith(prefix)) continue;
        const id = url.pathname.slice(prefix.length);
        const change = changes.get(id);
        if (change?.command.action === action && change.status === "EXECUTED") {
          jobReads.push(id);
          return send({status: action === photoRecoveryAction ? state.photoRecoveryStatus ?? "PREPARED" : action === photoAction ? "PROVIDER_PROOF_REQUIRED" : action === signatureRecoveryAction ? "PREPARED" : state.jobStatus});
        }
      }
    }
    if (scoped && method === "GET" && url.pathname.startsWith(`${registryPath}/address-receipts/`) && !url.search) {
      const id = url.pathname.slice(`${registryPath}/address-receipts/`.length);
      const change = changes.get(id);
      if (change?.command.action === savedAddressAction && change.status === "EXECUTED") {
        return send({status: "ERASED_RETAINING_HISTORY"});
      }
    }
    unexpected.push(`${method} ${url.pathname}${url.search}`);
    return send(missing, 404);
  });
  return {session, reads, previews, proposals, approvals, jobReads, state, unexpected};
}

test.use({serviceWorkers: "block"});

test("erasure preview sends opaque IDs in the POST body and keeps observations read-only", async ({page}) => {
  const mock = await fixture(page);
  await page.goto(pagePath);
  await expect(page.getByRole("heading", {name: "Data erasure review"})).toBeVisible();
  await expect(page.getByText("IN · Catalog version 1 · Registry revision 2")).toBeVisible();
  await expect(page.getByText("A preview does not authorize or execute deletion.")).toBeVisible();
  await page.getByText("Review data categories and required checks (2)").click();
  await expect(page.getByText("Media — private assets", {exact: true})).toBeVisible();

  const form = page.getByRole("form", {name: "Preview account erasure"});
  const subject = form.getByLabel("Account identifier");
  const submit = form.getByRole("button", {name: "Preview retention decisions"});
  await subject.fill("unexpected free text");
  await submit.click();
  await expect(page.getByRole("alert")).toHaveText("Enter the exact account identifier.");
  expect(mock.previews).toHaveLength(0);

  await subject.fill(countrySubject);
  await submit.click();
  await expect(subject).toHaveValue("");
  await expect(page.getByRole("heading", {name: "Review results"})).toBeVisible();
  await expect(page.getByText("Some source observations are available.")).toBeVisible();
  await expect(page.getByText(/No data was deleted\./)).toBeVisible();
  await expect(page.getByRole("region", {name: "Identity observations"}).getByText(/Live sessions still observed/)).toBeVisible();
  const media = page.getByRole("region", {name: "Private media observations"});
  await expect(media.getByText(/12 private records in the bounded inventory/)).toBeVisible();
  await expect(media.getByText(/2 present · 1 reported missing · 1 unverified/)).toBeVisible();
  await expect(media.getByText(/2 with provider hold status unverified/)).toBeVisible();
  await expect(media.getByText(/does not verify older storage versions/)).toBeVisible();
  await expect(page.getByRole("button", {name: /delete|execute/i})).toHaveCount(0);

  const accessibility = await new AxeBuilder({page}).analyze();
  expect(accessibility.violations.filter(violation => ["serious", "critical"].includes(violation.impact ?? ""))).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);

  await page.getByRole("button", {name: "Clear preview"}).click();
  await expect(page.getByRole("heading", {name: "Review results"})).toHaveCount(0);
  await expect(media).toHaveCount(0);
  await expect(subject).toHaveValue("");

  await page.getByLabel("Jurisdiction").selectOption("GLOBAL");
  await expect(page.getByText("GLOBAL · Catalog version 1 · Registry revision 2")).toBeVisible();
  await subject.fill(globalSubject);
  await submit.click();
  await expect(page.getByRole("region", {name: "Identity observations"})).toBeVisible();
  await expect(media).toHaveCount(0);
  await expect(subject).toHaveValue("");
  expect([...new Set(mock.reads)]).toEqual(["?jurisdiction=IN", "?jurisdiction=GLOBAL"]);
  expect(mock.previews.map(({path, input}) => ({path, input}))).toEqual([
    {path: `${registryPath}/preview`, input: {jurisdiction: "IN", subject_id: countrySubject}},
    {path: `${registryPath}/preview`, input: {jurisdiction: "GLOBAL", subject_id: globalSubject}},
  ]);
  for (const entry of mock.previews) {
    expect(entry.headers["x-csrf-token"]).toBe(mock.session.csrf_token);
    expect(entry.headers["content-type"]).toBe("application/json");
    expect(Object.values(entry.headers).join(" ")).not.toContain(entry.input.subject_id);
    expect(page.url()).not.toContain(entry.input.subject_id);
    await expect(page.getByText(entry.input.subject_id)).toHaveCount(0);
  }
  const storedSubject = await page.evaluate(subjects => [localStorage, sessionStorage].some(storage =>
    Object.keys(storage).some(key => subjects.some(id =>
      key.includes(id) || (storage.getItem(key) ?? "").includes(id),
    )),
  ), [countrySubject, globalSubject]);
  expect(storedSubject).toBe(false);
  expect(mock.unexpected).toEqual([]);
});

test("storage-bound signatures require exact storage terms and a separate verified job", async ({page}) => {
  const mock = await fixture(page, "scoped");
  mock.state.countryRetention = "erase";
  mock.state.unusedSignatureEnabled = true;
  const title = "Request storage-bound delivery signature erasure";
  const form = page.getByRole("form", {name: title});
  await page.goto(pagePath);
  await expect(page.getByRole("form", {name: "Request unused delivery signature version erasure"})).toBeVisible();
  await expect(form).toHaveCount(0);
  mock.state.boundSignatureEnabled = true;
  await page.reload();
  await expect(page.getByRole("region", {name: title}).getByText("Approved minimum retention is 90 days.")).toBeVisible();

  const rider = "30000000-0000-4000-8000-000000000003";
  const generation = "a0000000-0000-4000-8000-000000000004";
  const fingerprint = "a".repeat(64);
  const reason = "Reviewed the exact provisioned signature storage generation";
  await form.getByLabel("Account identifier for erasure").fill(rider);
  await form.getByLabel("Storage generation ID").fill(generation);
  await form.getByLabel("Storage descriptor SHA-256").fill(fingerprint + "f");
  await form.getByLabel("Approval reason").fill(reason);
  await form.getByRole("checkbox").check();
  await form.getByRole("button", {name: "Request independent approval"}).click();
  await expect(form.getByRole("alert")).toHaveText("Enter the exact storage generation ID and lowercase SHA-256 fingerprint.");
  expect(mock.proposals).toHaveLength(0);
  await form.getByLabel("Storage descriptor SHA-256").fill(fingerprint);
  await form.getByRole("button", {name: "Request independent approval"}).click();
  await expect(form.getByRole("status")).toContainText("Request submitted for independent approval.");
  expect(mock.proposals).toEqual([{input: {domain: "POLICY", action: boundSignatureAction, target_id: rider, reason,
    payload: {jurisdiction: "NG", expected_revision: 2, evidence_id: policyEvidence, namespace_id: generation, descriptor_sha256: fingerprint}},
    csrf: mock.session.csrf_token, correlation: expect.stringMatching(/^admin-web-[a-f0-9-]{36}$/)}]);

  await form.getByRole("link", {name: "Review privileged operations"}).click();
  const row = page.getByRole("row").filter({hasText: "storage-bound delivery signature erasure"});
  await expect(row.getByText("Awaiting another administrator")).toBeVisible();
  await expect(row.getByText(fingerprint, {exact: true})).toHaveCount(0);
  expect(mock.jobReads).toHaveLength(0);
  mock.session.subject_id = "admin-independent-bound-signature-reviewer";
  await page.reload();
  await row.getByText("Review", {exact: true}).click();
  await expect(row.getByText(/NG policy revision 2/)).toBeVisible();
  await expect(row.getByText(generation, {exact: true})).toBeVisible();
  await expect(row.getByText(fingerprint, {exact: true})).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);
  await row.getByRole("button", {name: "Approve", exact: true}).click();
  const approval = row.getByText("Approved · Job status", {exact: true});
  await expect(approval).toBeVisible();
  await expect(row.getByText(fingerprint, {exact: true})).toHaveCount(0);
  expect(mock.approvals).toEqual([{id: boundSignatureChangeID, input: {expected_revision: 1}, csrf: mock.session.csrf_token}]);

  await approval.click();
  const status = row.getByRole("status");
  await expect(status).toHaveText("Queued");
  await expect(row.getByText("Eligible versions verified deleted")).toHaveCount(0);
  mock.state.jobStatus = "VERIFIED";
  await expect(status).toHaveText("Eligible versions verified deleted", {timeout: 8_000});
  expect(new Set(mock.jobReads)).toEqual(new Set([boundSignatureChangeID]));
  expect(mock.unexpected).toEqual([]);
  expect(page.url()).not.toContain(generation);
  expect(page.url()).not.toContain(rider);
});

test("signature restore recovery shows the exact incident to an independent approver and reports only a reservation", async ({page}) => {
  const mock = await fixture(page, "scoped");
  mock.state.countryRetention = "erase";
  const title = "Request delivery signature restore recovery";
  const form = page.getByRole("form", {name: title});
  await page.goto(pagePath);
  await expect(page.getByText(/Registry revision 2/)).toBeVisible();
  await expect(form).toHaveCount(0);
  mock.state.signatureRecoveryEnabled = true;
  await page.reload();
  const rider = "30000000-0000-4000-8000-000000000003";
  const reason = "Reviewed the quarantined incident and exact pending receipt";
  const payload = {
    jurisdiction: "NG", expected_revision: 2, evidence_id: policyEvidence,
    namespace_id: "a0000000-0000-4000-8000-000000000004", descriptor_sha256: "a".repeat(64),
    restore_id: "b0000000-0000-4000-8000-000000000004", source_generation: 19, source_checkpoint_sha256: "b".repeat(64),
    source_inventory_sha256: "c".repeat(64), asset_id: "d0000000-0000-4000-8000-000000000004",
    anchor_sha256: "d".repeat(64), prior_pending_sha256: "e".repeat(64),
  };
  await form.getByLabel("Account identifier for erasure").fill(rider);
  await form.getByLabel("Storage generation ID").fill(payload.namespace_id);
  await form.getByLabel("Storage descriptor SHA-256").fill(payload.descriptor_sha256);
  await form.getByLabel("Restore incident ID").fill(payload.restore_id);
  await form.getByLabel("Source checkpoint generation").fill(String(payload.source_generation));
  await form.getByLabel("Source checkpoint SHA-256").fill(payload.source_checkpoint_sha256);
  await form.getByLabel("Source inventory SHA-256").fill(payload.source_inventory_sha256);
  await form.getByLabel("Exact signature asset ID").fill(payload.asset_id);
  await form.getByLabel("Asset anchor SHA-256").fill(payload.anchor_sha256);
  await form.getByLabel("Prior pending receipt SHA-256").fill(payload.prior_pending_sha256);
  await form.getByLabel("Approval reason").fill(reason);
  await form.getByRole("checkbox").check();
  await form.getByRole("button", {name: "Request independent approval"}).click();
  await expect(form.getByRole("status")).toContainText("Request submitted for independent approval.");
  expect(mock.proposals.map(entry => entry.input)).toEqual([{domain: "POLICY", action: signatureRecoveryAction, target_id: rider, reason, payload}]);

  await form.getByRole("link", {name: "Review privileged operations"}).click();
  const row = page.getByRole("row").filter({hasText: "delivery signature restore recovery"});
  await expect(row.getByText("Awaiting another administrator")).toBeVisible();
  expect(mock.jobReads).toHaveLength(0);
  mock.session.subject_id = "admin-independent-signature-recovery-reviewer";
  await page.reload();
  await row.getByText("Review", {exact: true}).click();
  await expect(row.getByText(payload.prior_pending_sha256, {exact: true})).toBeVisible();
  await expect(row.getByText(payload.source_inventory_sha256, {exact: true})).toBeVisible();
  await expect(row.getByText(payload.restore_id, {exact: true})).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);
  await row.getByRole("button", {name: "Approve", exact: true}).click();
  await row.getByText("Approved · Recovery reservation", {exact: true}).click();
  await expect(row.getByRole("status")).toHaveText("Approval prepared. Check recovery and restore verification separately.");
  expect(mock.approvals).toEqual([{id: signatureRecoveryChangeID, input: {expected_revision: 1}, csrf: mock.session.csrf_token}]);
  expect(mock.jobReads).toEqual([signatureRecoveryChangeID]);
  expect(mock.unexpected).toEqual([]);
});

test("historical private media observations keep retained data, markers and incomplete listings distinct", async ({page}) => {
  const mock = await fixture(page);
  const base = {sampled_rows: 2, with_data: 0, markers_only: 0, observed_empty: 0, truncated: 0, unversioned: 0, unverified: 0};
  mock.state.versionStorage = {...base, with_data: 1, markers_only: 1};
  await page.goto(pagePath);
  const form = page.getByRole("form", {name: "Preview account erasure"});
  const history = page.getByRole("region", {name: "Historical storage versions"});
  const previewAccount = async () => {
    await form.getByLabel("Account identifier").fill(countrySubject);
    await form.getByRole("button", {name: "Preview retention decisions"}).click();
  };
  const value = (label: string) => history.getByText(label, {exact: true}).locator("..").locator("dd");
  await previewAccount();
  await expect(value("Keys with data versions")).toHaveText("1");
  await expect(page.getByRole("region", {name: "Original and derived storage versions"})).toHaveCount(0);
  await expect(value("Keys with delete markers only")).toHaveText("1");
  await expect(history.getByText(/sampled 2 exact object keys/)).toBeVisible();
  await expect(history.getByText(/Physical erasure requires separate verification/)).toBeVisible();
  const accessibility = await new AxeBuilder({page}).analyze();
  expect(accessibility.violations.filter(violation => ["serious", "critical"].includes(violation.impact ?? ""))).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);

  await page.getByRole("button", {name: "Clear preview"}).click();
  await expect(history).toHaveCount(0);
  mock.state.versionStorage = {...base, observed_empty: 1, truncated: 1};
  await previewAccount();
  await expect(value("Empty listings")).toHaveText("1");
  await expect(value("Incomplete version listings")).toHaveText("1");
  await expect(history.getByText(/only what the provider returned for that sampled key/)).toBeVisible();
  await expect(page.getByRole("button", {name: /delete|execute|request independent approval/i})).toHaveCount(0);
  await expect(page.getByText(/No data was deleted\./)).toBeVisible();

  await page.getByLabel("Jurisdiction").selectOption("GLOBAL");
  await expect(history).toHaveCount(0);
  expect(mock.previews.map(preview => preview.input)).toEqual([
    {jurisdiction: "IN", subject_id: countrySubject}, {jurisdiction: "IN", subject_id: countrySubject},
  ]);
  expect(mock.unexpected).toEqual([]);
});

test("media namespace observations distinguish retained data from incomplete scope and keep exact history separate", async ({page}) => {
  const mock = await fixture(page);
  mock.state.versionStorage = {sampled_rows: 1, with_data: 1, markers_only: 0, observed_empty: 0, truncated: 0, unversioned: 0, unverified: 0};
  const emptyFacts = {original_data: 0, recorded_derivative_data: 0, additional_derivative_data: 0, delete_markers: 0, unexpected_paths: 0};
  mock.state.versionNamespace = {sampled_rows: 2, complete: 1, truncated: 1, unversioned: 0, unavailable: 0,
    original_data: 1, recorded_derivative_data: 1, additional_derivative_data: 1, delete_markers: 1, unexpected_paths: 1};
  await page.goto(pagePath);
  const form = page.getByRole("form", {name: "Preview account erasure"});
  const namespace = page.getByRole("region", {name: "Original and derived storage versions"});
  const history = page.getByRole("region", {name: "Historical storage versions"});
  const showPreview = async () => {
    await form.getByLabel("Account identifier").fill(countrySubject);
    await form.getByRole("button", {name: "Preview retention decisions"}).click();
  };
  const count = (label: string) => namespace.getByText(label, {exact: true}).locator("..").locator("dd");
  await showPreview();
  await expect(history).toBeVisible();
  for (const label of ["Complete provider listings", "Listings cut short", "Records with original data", "Records with saved derivative data",
    "Records with additional derivative data", "Records with delete markers", "Records with unexpected paths"]) {
    await expect(count(label)).toHaveText("1");
  }
  await expect(namespace.getByText(/does not establish retention eligibility or physical deletion/)).toBeVisible();
  const accessibility = await new AxeBuilder({page}).analyze();
  expect(accessibility.violations.filter(violation => ["serious", "critical"].includes(violation.impact ?? ""))).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);

  await page.getByRole("button", {name: "Clear preview"}).click();
  await expect(namespace).toHaveCount(0);
  mock.state.versionNamespace = {sampled_rows: 2, complete: 0, truncated: 0, unversioned: 1, unavailable: 1, ...emptyFacts};
  await showPreview();
  await expect(count("Records on unversioned storage")).toHaveText("1");
  await expect(count("Unavailable listings")).toHaveText("1");
  await expect(count("Records with original data")).toHaveText("0");
  await expect(page.getByRole("button", {name: /delete|execute|request independent approval/i})).toHaveCount(0);
  await page.getByLabel("Jurisdiction").selectOption("GLOBAL");
  await expect(namespace).toHaveCount(0);
  expect(mock.previews.map(preview => preview.input)).toEqual([
    {jurisdiction: "IN", subject_id: countrySubject}, {jurisdiction: "IN", subject_id: countrySubject},
  ]);
  expect(mock.unexpected).toEqual([]);
});

for (const restriction of ["stale", "denied", "disabled"] as const) {
  test(`erasure preview is unavailable when access is ${restriction}`, async ({page}) => {
    const mock = await fixture(page, restriction);
    await page.goto(pagePath);
    if (restriction === "stale") {
      await expect(page.getByRole("link", {name: "Refresh verification"})).toHaveAttribute("href", "/login?reauth=mfa");
    } else if (restriction === "denied") {
      await expect(page.getByText("This registry is unavailable for your role or selected country.")).toBeVisible();
    } else {
      await expect(page.getByRole("alert")).toHaveText("The erasure registry is disabled in this environment.");
    }
    await expect(page.getByRole("form", {name: "Preview account erasure"})).toHaveCount(0);
    expect([...new Set(mock.reads)]).toEqual(restriction === "denied" ? [] : ["?jurisdiction=IN"]);
    expect(mock.previews).toEqual([]);
    expect(mock.unexpected).toEqual([]);
  });
}

test("India-only notification preference erasure retries exactly and requires a separate authorized reviewer", async ({page},testInfo) => {
  if (testInfo.project.name === "mobile-chromium") await page.setViewportSize({width:320,height:900});
  const mock = await fixture(page, "notification");
  await page.goto(pagePath);
  await expect(page.getByText("IN · Catalog version 1 · Registry revision 2")).toBeVisible();
  const request = page.getByRole("form", {name: "Request notification preference erasure"});
  await expect(request).toHaveCount(0);
  await page.getByLabel("Jurisdiction").selectOption("GLOBAL");
  await expect(request).toBeVisible();
  expect(mock.session.allowed_countries).toEqual(["IN"]);
  await page.screenshot({path:testInfo.outputPath("india-account-wide-form.png"),fullPage:true});
  await expect(page.getByText(/Approval by a different authorized administrator can permanently erase only/)).toBeVisible();
  const target = request.getByLabel("Account identifier for erasure");
  const reason = "Reviewed the request scope and registry evidence";
  await target.fill(globalSubject);
  await request.getByLabel("Approval reason").fill(reason);
  await request.getByRole("button", {name: "Request independent approval"}).click();
  await expect(request.getByRole("alert")).toContainText("confirm the scope");
  expect(mock.proposals).toHaveLength(0);

  const accessibility = await new AxeBuilder({page}).analyze();
  expect(accessibility.violations.filter(violation => ["serious", "critical"].includes(violation.impact ?? ""))).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);

  await request.getByRole("checkbox").check();
  await request.getByRole("button", {name: "Request independent approval"}).click();
  await expect(request.getByRole("alert")).toContainText("outcome could not be confirmed");
  await expect(target).toHaveValue("");
  await expect(target).toBeDisabled();
  await request.getByRole("button", {name: "Retry original erasure request"}).click();
  await expect(request.getByRole("status")).toContainText("Request submitted for independent approval.");
  expect(mock.proposals).toHaveLength(2);
  expect(mock.proposals[0]).toEqual({
    input: {domain: "POLICY", action: "ERASE_NOTIFICATION_PREFERENCES", target_id: globalSubject, reason,
      payload: {jurisdiction: "GLOBAL", expected_revision: 2, evidence_id: policyEvidence}},
    csrf: mock.session.csrf_token, correlation: expect.stringMatching(/^admin-web-[a-f0-9-]{36}$/),
  });
  expect(mock.proposals[1]).toEqual(mock.proposals[0]);
  expect(mock.previews).toHaveLength(0);
  expect(page.url()).not.toContain(globalSubject);
  await expect(page.getByText(globalSubject)).toHaveCount(0);

  await request.getByRole("link", {name: "Review privileged operations"}).click();
  const row = page.getByRole("row").filter({hasText: "Erase saved notification preferences"});
  await expect(row.getByText("Awaiting another administrator")).toBeVisible();
  mock.session.subject_id = "admin-reviewer-fixture";
  mock.session.capabilities = mock.session.capabilities.filter(capability => capability !== "admin.country.global");
  await page.reload();
  await expect(row.getByText("Restricted account")).toBeVisible();
  await row.getByText("Review", {exact: true}).click();
  await expect(row.getByRole("button", {name: "Approve"})).toBeDisabled();
  await expect(row.getByText(globalSubject, {exact: true})).toHaveCount(0);
  await expect(row.getByText(/Global policy revision/)).toHaveCount(0);

  mock.session.capabilities.push("admin.country.global");
  await page.reload();
  await row.getByText("Review", {exact: true}).click();
  await expect(row.getByText(/Global policy revision 2/)).toBeVisible();
  await expect(row.getByText(globalSubject, {exact: true}).last()).toBeVisible();
  await expect(row.getByRole("button", {name: "Approve"})).toBeEnabled();
  await page.screenshot({path:testInfo.outputPath("india-account-wide-review.png"),fullPage:true});
  expect(mock.unexpected).toEqual([]);
});

test("country erasure requires explicit retention and shows media approval separately from provider verification", async ({page}) => {
  const mock = await fixture(page, "scoped");
  const addresses = page.getByRole("region", {name: "Request saved address erasure"});
  const media = page.getByRole("region", {name: "Request private media version erasure"});
  const signatures = page.getByRole("region", {name: "Request unused delivery signature version erasure"});
  await page.goto(pagePath);
  await expect(page.getByText("NG · Catalog version 1 · Registry revision 2")).toBeVisible();
  await expect(page.getByRole("form", {name: "Preview account erasure"})).toBeVisible();
  await expect(addresses).toHaveCount(0);
  await expect(media).toHaveCount(0);

  mock.state.countryRetention = "missing";
  await page.reload();
  await expect(page.getByRole("alert")).toHaveText("The registry could not be verified. Refresh to try again.");
  await expect(addresses).toHaveCount(0);
  await expect(media).toHaveCount(0);

  mock.state.countryRetention = "erase";
  await page.reload();
  await expect(addresses.getByText("Approved minimum retention is 30 days.")).toBeVisible();
  await expect(media.getByText("Approved minimum retention is 90 days.")).toBeVisible();
  await expect(media.getByText(/Independent approval queues version erasure/)).toBeVisible();
  await expect(signatures).toHaveCount(0);
  mock.state.unusedSignatureEnabled = true;
  await page.reload();
  await expect(signatures.getByText("Approved minimum retention is 90 days.")).toBeVisible();
  await expect(signatures.getByText(/Required delivery evidence is retained/)).toBeVisible();
  await expect(page.getByLabel("Jurisdiction")).toHaveCount(0);

  const accessibility = await new AxeBuilder({page}).analyze();
  expect(accessibility.violations.filter(violation => ["serious", "critical"].includes(violation.impact ?? ""))).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);

  const addressSubject = "20000000-0000-4000-8000-000000000002";
  const mediaSubject = "synthetic-media-account-83";
  const riderSubject = "30000000-0000-4000-8000-000000000003";
  const reason = "Reviewed the country retention policy and account scope";
  await addresses.getByLabel("Account identifier for erasure").fill("non-uuid-address-account");
  await addresses.getByLabel("Approval reason").fill(reason);
  await addresses.getByRole("checkbox").check();
  await addresses.getByRole("button", {name: "Request independent approval"}).click();
  await expect(addresses.getByRole("alert")).toHaveText("Enter the exact account identifier.");
  expect(mock.proposals).toHaveLength(0);

  await addresses.getByLabel("Account identifier for erasure").fill(addressSubject);
  await addresses.getByRole("button", {name: "Request independent approval"}).click();
  await expect(addresses.getByRole("status")).toContainText("Request submitted for independent approval.");
  await media.getByLabel("Account identifier for erasure").fill(mediaSubject);
  await media.getByLabel("Approval reason").fill(reason);
  await media.getByRole("checkbox").check();
  await media.getByRole("button", {name: "Request independent approval"}).click();
  await expect(media.getByRole("status")).toContainText("Request submitted for independent approval.");
  await signatures.getByLabel("Account identifier for erasure").fill(riderSubject);
  await signatures.getByLabel("Approval reason").fill(reason);
  await signatures.getByRole("checkbox").check();
  await signatures.getByRole("button", {name: "Request independent approval"}).click();
  await expect(signatures.getByRole("status")).toContainText("Request submitted for independent approval.");
  expect(mock.proposals.map(({input, csrf}) => ({input, csrf}))).toEqual([
    {input: {domain: "POLICY", action: savedAddressAction, target_id: addressSubject, reason,
      payload: {jurisdiction: "NG", expected_revision: 2, evidence_id: policyEvidence}}, csrf: mock.session.csrf_token},
    {input: {domain: "POLICY", action: privateMediaAction, target_id: mediaSubject, reason,
      payload: {jurisdiction: "NG", expected_revision: 2, evidence_id: policyEvidence}}, csrf: mock.session.csrf_token},
    {input: {domain: "POLICY", action: unusedSignatureAction, target_id: riderSubject, reason,
      payload: {jurisdiction: "NG", expected_revision: 2, evidence_id: policyEvidence}}, csrf: mock.session.csrf_token},
  ]);
  expect(new Set(mock.proposals.map(({correlation}) => correlation)).size).toBe(3);
  expect(mock.previews).toHaveLength(0);
  expect(page.url()).not.toContain(addressSubject);
  expect(page.url()).not.toContain(mediaSubject);

  await media.getByRole("link", {name: "Review privileged operations"}).click();
  const addressRow = page.getByRole("row").filter({hasText: "saved address erasure"});
  const mediaRow = page.getByRole("row").filter({hasText: "private media version erasure"});
  const signatureRow = page.getByRole("row").filter({hasText: "unused delivery signature version erasure"});
  await expect(addressRow.getByText("Awaiting another administrator")).toBeVisible();
  await expect(mediaRow.getByText("Awaiting another administrator")).toBeVisible();
  await expect(signatureRow.getByText("Awaiting another administrator")).toBeVisible();
  expect(mock.approvals).toHaveLength(0);
  expect(mock.jobReads).toHaveLength(0);

  mock.session.subject_id = "admin-independent-country-reviewer";
  await page.reload();
  await addressRow.getByText("Review", {exact: true}).click();
  await expect(addressRow.getByText(/NG policy revision 2/)).toBeVisible();
  await addressRow.getByRole("button", {name: "Approve", exact: true}).click();
  const addressReceipt = addressRow.getByText("Executed · Erasure receipt", {exact: true});
  await expect(addressReceipt).toBeVisible();
  await addressReceipt.click();
  await expect(addressRow.getByRole("status")).toHaveText("Eligible saved-address copies erased. Required purchase evidence retained.");
  await mediaRow.getByText("Review", {exact: true}).click();
  await expect(mediaRow.getByText(/Approval queues version deletion/)).toBeVisible();
  await mediaRow.getByRole("button", {name: "Approve", exact: true}).click();
  const approvedJob = mediaRow.getByText("Approved · Job status", {exact: true});
  await expect(approvedJob).toBeVisible();
  await expect(mediaRow.getByText("Executed", {exact: true})).toHaveCount(0);
  const mediaChange = `change-${privateMediaAction.toLowerCase()}`;
  const signatureChange = `change-${unusedSignatureAction.toLowerCase()}`;
  await signatureRow.getByText("Review", {exact: true}).click();
  await expect(signatureRow.getByText(/NG policy revision 2/)).toBeVisible();
  await signatureRow.getByRole("button", {name: "Approve", exact: true}).click();
  const approvedSignature = signatureRow.getByText("Approved · Job status", {exact: true});
  await expect(approvedSignature).toBeVisible();
  expect(mock.approvals).toEqual([
    {id: `change-${savedAddressAction.toLowerCase()}`, input: {expected_revision: 1}, csrf: mock.session.csrf_token},
    {id: mediaChange, input: {expected_revision: 1}, csrf: mock.session.csrf_token},
    {id: signatureChange, input: {expected_revision: 1}, csrf: mock.session.csrf_token},
  ]);
  expect(mock.jobReads).toHaveLength(0);

  await approvedJob.click();
  const status = mediaRow.getByRole("status");
  const verified = "Eligible versions verified deleted";
  await expect(status).toHaveText("Queued");
  await approvedSignature.click();
  await expect(signatureRow.getByRole("status")).toHaveText("Queued");
  await expect(mediaRow.getByText(verified)).toHaveCount(0);
  await expect(signatureRow.getByText(verified)).toHaveCount(0);
  mock.state.jobStatus = "BLOCKED";
  await expect(status).toHaveText("Blocked by retention or authority", {timeout: 8_000});
  await expect(signatureRow.getByRole("status")).toHaveText("Blocked by retention or authority", {timeout: 8_000});
  await expect(mediaRow.getByText(verified)).toHaveCount(0);
  mock.state.jobStatus = "VERIFIED";
  await expect(status).toHaveText(verified, {timeout: 8_000});
  await expect(signatureRow.getByRole("status")).toHaveText(verified, {timeout: 8_000});
  expect(new Set(mock.jobReads)).toEqual(new Set([mediaChange, signatureChange]));
  expect(mock.unexpected).toEqual([]);
});


test("India unused-photo review retries exactly and never reports storage deletion as complete", async ({page}, testInfo) => {
  const mock = await fixture(page, "photo");
  mock.state.countryRetention = "erase";
  mock.state.unusedPhotoEnabled = true;
  await page.goto(pagePath);
  const form = page.getByRole("form", {name: "Request unused delivery photo reservation"});
  await expect(form).toBeVisible();
  const rider="10000000-0000-4000-8000-000000000016";
  const payload={jurisdiction:"IN", expected_revision:2, evidence_id:policyEvidence,
    task_id:"10000000-0000-4000-8000-000000000011", order_id:"10000000-0000-4000-8000-000000000012",
    customer_id:"10000000-0000-4000-8000-000000000013",used_photo_id:"10000000-0000-4000-8000-000000000014",
    asset_id:"10000000-0000-4000-8000-000000000015",expected_asset_revision:3};
  await form.getByLabel("Account identifier for erasure").fill(rider);
  for(const [label,value] of [["Completed delivery task ID",payload.task_id],["Completed product order ID",payload.order_id],
    ["Order customer ID",payload.customer_id],["Retained delivery photo ID",payload.used_photo_id],["Unused delivery photo ID",payload.used_photo_id]] as const) {
    await form.getByLabel(label).fill(value);
  }
  await form.getByLabel("Approval reason").fill("Reviewed the exact unused India delivery photo and retention");
  await form.getByRole("checkbox").check();
  await form.getByRole("button",{name:"Request independent approval"}).click();
  await expect(form.getByRole("alert")).toContainText("two different photo identifiers");
  expect(mock.proposals).toHaveLength(0);
  await form.getByLabel("Unused delivery photo ID").fill(payload.asset_id);
  const accessibility=await new AxeBuilder({page}).analyze();
  expect(accessibility.violations.filter(v=>["serious","critical"].includes(v.impact??""))).toEqual([]);
  expect(await page.evaluate(()=>document.documentElement.scrollWidth>window.innerWidth)).toBe(false);
  await page.evaluate(()=>{window.scrollTo(0,0);});
  await page.screenshot({path:testInfo.outputPath("unused-photo-form.png"),fullPage:true});
  await form.getByRole("button",{name:"Request independent approval"}).click();
  await expect(form.getByRole("alert")).toContainText("outcome could not be confirmed");
  await expect(form.getByLabel("Unused delivery photo ID")).toBeDisabled();
  await form.getByRole("button",{name:"Retry original erasure request"}).click();
  await expect(form.getByRole("status")).toContainText("submitted for independent approval");
  expect(mock.proposals).toHaveLength(2);
  expect(mock.proposals[1]).toEqual(mock.proposals[0]);
  expect(mock.proposals[0]?.input.payload).toEqual(payload);
  await form.getByRole("link",{name:"Review privileged operations"}).click();
  const row=page.getByRole("row").filter({hasText:"unused delivery photo reservation"});
  await expect(row.getByText("Awaiting another administrator")).toBeVisible();
  mock.session.subject_id="admin-independent-india-photo-reviewer";
  await page.reload();
  await row.getByText("Review",{exact:true}).click();
  for(const value of [payload.task_id,payload.order_id,payload.customer_id,payload.used_photo_id,payload.asset_id]) {
    await expect(row.getByText(value,{exact:true})).toBeVisible();
  }
  await expect(row.getByText(/Original and derived storage deletion still requires separate proof/)).toBeVisible();
  await row.getByRole("button",{name:"Approve",exact:true}).click();
  await row.getByText("Approved · Storage proof required",{exact:true}).click();
  await expect(row.getByRole("status")).toHaveText("New media links disabled for the unused photo. Original and derived storage deletion remains unverified.");
  await row.screenshot({path:testInfo.outputPath("unused-photo-receipt.png")});
  if(testInfo.project.name === "mobile-chromium") expect(await page.locator(".operations-table").evaluate(table=>table.scrollWidth>table.clientWidth)).toBe(false);
  expect(mock.approvals).toEqual([{id:photoChangeID,input:{expected_revision:1},csrf:mock.session.csrf_token}]);
  expect(mock.jobReads).toEqual([photoChangeID]);
  mock.state.unusedPhotoEnabled=false;
  await page.reload();
  await row.getByText("Approved · Storage proof required",{exact:true}).click();
  await expect(row.getByRole("status")).toContainText("remains unverified");
  await page.goto(pagePath);
  await expect(page.getByText(/IN · Catalog version/)).toBeVisible();
  await expect(form).toHaveCount(0);
  expect(mock.unexpected).toEqual([]);
  expect(page.url()).not.toContain(payload.asset_id);
});


test("India physical-photo approval binds both storage copies and recovers the original request",async({page},testInfo)=>{
  if(testInfo.project.name==="mobile-chromium")await page.setViewportSize({width:320,height:740});
  const mock=await fixture(page,"photo");mock.state.countryRetention="erase";mock.state.boundPhotoEnabled=true;
  await page.goto(pagePath);
  const form=page.getByRole("form",{name:"Request delivery photo storage erasure"});await expect(form).toBeVisible();
  const payload={jurisdiction:"IN",expected_revision:2,evidence_id:policyEvidence,
    task_id:"10000000-0000-4000-8000-000000000011",order_id:"10000000-0000-4000-8000-000000000012",customer_id:"10000000-0000-4000-8000-000000000013",used_photo_id:"10000000-0000-4000-8000-000000000014",asset_id:"10000000-0000-4000-8000-000000000015",expected_asset_revision:4,
    namespace_id:"10000000-0000-4000-8000-000000000017",descriptor_sha256:"d".repeat(64),reservation_change_id:photoChangeID};
  await form.getByLabel("Account identifier for erasure").fill("10000000-0000-4000-8000-000000000016");
  for(const [label,value] of [["Completed delivery task ID",payload.task_id],["Completed product order ID",payload.order_id],["Order customer ID",payload.customer_id],["Retained delivery photo ID",payload.used_photo_id],["Unused delivery photo ID",payload.asset_id],["Storage generation ID",payload.namespace_id],["Storage descriptor SHA-256",payload.descriptor_sha256],["Existing photo reservation ID",payload.reservation_change_id]] as const)await form.getByLabel(label).fill(value);
  await form.getByLabel("Approval reason").fill("Reviewed both India photo storage copies and prior reservation");await form.getByRole("checkbox").check();
  const a11y=await new AxeBuilder({page}).analyze();expect(a11y.violations.filter(v=>["serious","critical"].includes(v.impact??""))).toEqual([]);
  expect(await page.evaluate(()=>document.documentElement.scrollWidth>window.innerWidth)).toBe(false);
  await form.screenshot({path:testInfo.outputPath("bound-photo-form.png")});
  await form.getByRole("button",{name:"Request independent approval"}).click();await expect(form.getByRole("alert")).toContainText("outcome could not be confirmed");
  await expect(form.getByLabel("Existing photo reservation ID")).toBeDisabled();await form.getByRole("button",{name:"Retry original erasure request"}).click();await expect(form.getByRole("status")).toContainText("submitted for independent approval");
  expect(mock.proposals).toHaveLength(2);expect(mock.proposals[1]).toEqual(mock.proposals[0]);expect(mock.proposals[0]?.input.payload).toEqual(payload);
  await form.getByRole("link",{name:"Review privileged operations"}).click();const row=page.getByRole("row").filter({hasText:"delivery photo storage erasure"});await expect(row.getByText("Awaiting another administrator")).toBeVisible();
  mock.session.subject_id="admin-independent-india-photo-eraser";await page.reload();await row.getByText("Review",{exact:true}).click();
  for(const value of [payload.task_id,payload.order_id,payload.customer_id,payload.used_photo_id,payload.asset_id,payload.namespace_id,payload.descriptor_sha256,payload.reservation_change_id])await expect(row.getByText(value,{exact:true})).toBeVisible();
  await expect(row.getByText(/Approval queues deletion of both the original and processed/)).toBeVisible();
  await page.evaluate(()=>{window.scrollTo(0,0);});await page.screenshot({path:testInfo.outputPath("bound-photo-review.png"),fullPage:true});
  await row.getByRole("button",{name:"Approve",exact:true}).click();await row.getByText("Approved · Job status",{exact:true}).click();await expect(row.getByRole("status")).toHaveText("Queued");
  expect(mock.approvals).toEqual([{id:boundPhotoChangeID,input:{expected_revision:1},csrf:mock.session.csrf_token}]);
  mock.state.jobStatus="BLOCKED";await expect(row.getByRole("status")).toHaveText("Blocked by retention or authority",{timeout:8000});
  mock.state.jobStatus="VERIFIED";await expect(row.getByRole("status")).toHaveText("Eligible versions verified deleted",{timeout:8000});
  await page.evaluate(()=>{window.scrollTo(0,0);});await page.screenshot({path:testInfo.outputPath("bound-photo-receipt.png"),fullPage:true});
  mock.state.boundPhotoEnabled=false;await page.goto(pagePath);await expect(page.getByRole("form",{name:"Request delivery photo storage erasure"})).toHaveCount(0);await page.goto("/operations");await row.getByText("Approved · Job status",{exact:true}).click();await expect(row.getByRole("status")).toHaveText("Eligible versions verified deleted");
  expect(mock.unexpected).toEqual([]);
});

test("India photo recovery preserves exact approval and reports reservation status for read-only reviewers", async ({page}, testInfo) => {
  const mock = await fixture(page, "photo");
  mock.state.countryRetention = "erase";
  await page.setViewportSize({width: 320, height: 800});
  const title = "Request delivery photo restore recovery";
  const form = page.getByRole("form", {name: title});
  await page.goto(pagePath);
  await expect(page.getByRole("heading", {name: "Account preview"})).toBeVisible();
  await expect(form).toHaveCount(0);
  mock.state.photoRecoveryEnabled = true;
  await page.reload();
  const payload = {jurisdiction: "IN", expected_revision: 2, evidence_id: policyEvidence,
    namespace_id: "a0000000-0000-4000-8000-000000000004", descriptor_sha256: "a".repeat(64),
    restore_id: "b0000000-0000-4000-8000-000000000004", source_generation: 19, source_checkpoint_sha256: "b".repeat(64),
    source_inventory_sha256: "c".repeat(64), asset_id: "d0000000-0000-4000-8000-000000000004",
    anchor_sha256: "d".repeat(64), prior_pending_sha256: "e".repeat(64)};
  const rider = "30000000-0000-4000-8000-000000000003";
  await form.getByLabel("Account identifier for erasure").fill(rider);
  for (const [label, value] of [
    ["Storage generation ID", payload.namespace_id], ["Storage descriptor SHA-256", payload.descriptor_sha256],
    ["Restore incident ID", payload.restore_id], ["Source checkpoint generation", String(payload.source_generation)],
    ["Source checkpoint SHA-256", payload.source_checkpoint_sha256], ["Source inventory SHA-256", payload.source_inventory_sha256],
    ["Exact photo asset ID", payload.asset_id], ["Asset anchor SHA-256", payload.anchor_sha256], ["Prior pending receipt SHA-256", payload.prior_pending_sha256],
  ] as const) await form.getByLabel(label).fill(value);
  const reason = "Reviewed both exact India photo copies and the restore incident";
  await form.getByLabel("Approval reason").fill(reason);
  await form.getByRole("checkbox").check();
  expect(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)).toBe(false);
  expect((await new AxeBuilder({page}).include(`form[aria-label="${title}"]`).analyze()).violations.filter(item => item.impact === "serious" || item.impact === "critical")).toEqual([]);
  await form.screenshot({path: testInfo.outputPath("india-photo-recovery-form.png")});
  await form.getByRole("button", {name: "Request independent approval"}).click();
  await expect(form.getByRole("alert")).toContainText("outcome could not be confirmed");
  await form.getByRole("button", {name: "Retry original erasure request"}).click();
  await expect(form.getByRole("status")).toContainText("Request submitted for independent approval.");
  expect(mock.proposals.map(entry => entry.input)).toEqual([
    {domain: "POLICY", action: photoRecoveryAction, target_id: rider, reason, payload},
    {domain: "POLICY", action: photoRecoveryAction, target_id: rider, reason, payload},
  ]);
  await form.getByRole("link", {name: "Review privileged operations"}).click();
  const row = page.getByRole("row").filter({hasText: "delivery photo restore recovery"});
  await expect(row.getByText("Awaiting another administrator")).toBeVisible();
  mock.session.subject_id = "admin-independent-photo-recovery-reviewer";
  await page.reload();
  await row.getByText("Review", {exact: true}).click();
  await expect(row.getByText(payload.prior_pending_sha256, {exact: true})).toBeVisible();
  await expect(row.getByText("Exact photo asset ID")).toBeVisible();
  await row.getByRole("button", {name: "Approve", exact: true}).click();
  mock.session.permissions = [{section: "PROGRAM_SETUP", action: "READ", allowed: true}];
  for (const [status, text] of [
    ["PREPARED", "Approval prepared. Check execution and restore reconciliation separately."],
    ["RUNNING", "Recovery claimed. Completion and serving require separate verification."],
    ["BLOCKED", "Recovery unavailable for this approval. Check the current restore incident and reconciliation status."],
  ] as const) {
    mock.state.photoRecoveryStatus = status;
    await page.reload();
    await row.getByText("Approved · Photo recovery reservation", {exact: true}).click();
    await expect(row.getByRole("status")).toHaveText(text);
  }
  expect(mock.approvals).toEqual([{id: photoRecoveryChangeID, input: {expected_revision: 1}, csrf: mock.session.csrf_token}]);
  expect(mock.unexpected).toEqual([]);
});
