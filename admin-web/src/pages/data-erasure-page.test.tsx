import {act, fireEvent, render, screen, within} from "@testing-library/react";
import {QueryClient, QueryClientProvider} from "@tanstack/react-query";
import {MemoryRouter, Outlet, Route, Routes} from "react-router";
import {afterEach, expect, it, vi} from "vitest";
import type {AdminOperationInput, AdminSession} from "../api/client";
import {boundPhotoRecoveryAction, photoRecoveryFields, getPhotoRecoveryStatus, canReadPhotoRecovery, parseErasurePayload, canManageErasure, boundDeliveryPhotoErasureAction, parseBoundDeliveryPhotoPayload, deliveryPhotoFields, unusedDeliveryPhotoTombstoneAction, getDeliveryPhotoTombstoneStatus, parseUnusedDeliveryPhotoPayload, boundDeliverySignatureErasureAction, boundSignatureRecoveryAction, getAddressErasureStatus, getMediaErasureStatus, getSignatureRecoveryStatus, privateMediaErasureAction, signatureRecoveryFields, unusedDeliverySignatureErasureAction} from "../api/data-erasure";
import type {ErasureWorkspace, MediaVersionStorage} from "../api/data-erasure";
import {adminSession, operationPage} from "../test/fixtures";
import {DataErasurePage} from "./data-erasure-page";

const scopePath = "/admin/api/v1/policies/data-erasure";
const subject = "opaque-account-only-in-post";
const timestamp = "2026-11-06T07:00:00Z";
const field = {id: "media.private_assets", owner: "media", physical_scope: "TENANT_COUNTRY", classification: "RESTRICTED_PRIVATE_MEDIA", required_checks: ["OBJECT_VERSIONS", "HOLD"], authority_protected: false};
const workspace = (jurisdiction: string) => ({jurisdiction, catalog_version: 1, catalog_fingerprint: "e".repeat(64), fields: jurisdiction === "GLOBAL" ? [] : [field], revision: 0, policy_active: false, evidence_reference_current: false, execution_enabled: false});
const media = {jurisdiction: "IN", observed_at: timestamp,
  inventory: {asset_rows: 2, pending_upload: 0, pending_scan: 0, ready: 1, rejected: 0, expired: 0, tombstoned: 1, cleanup_pending: 1, resource_bound: 1, truncated: false},
  storage: {sampled_rows: 2, present: 1, missing_current: 0, unverified: 1, active_retention: 1, elapsed_retention: 0, retention_unverified: 0, legal_hold_on: 1, legal_hold_off: 0, legal_hold_unverified: 0},
};
const emptyVersionSample: MediaVersionStorage = {sampled_rows: 0, with_data: 0, markers_only: 0, observed_empty: 0, truncated: 0, unversioned: 0, unverified: 0};
const preview = {...workspace("IN"), checked_at: timestamp, source_facts: "PARTIAL", findings: [{field_id: field.id, decision: "HELD", reason: "CURRENT_HOLD"}],
  identity_source_assessment: {state: "OBSERVED", facts: {jurisdiction: "IN", observed_at: timestamp, fields: [{field_id: "identity.session_history", present: true, blockers: ["UNREVOKED_UNEXPIRED_SESSIONS"]}]}},
  media_source_assessment: {state: "OBSERVED", facts: media},
};
const permission = {section: "PROGRAM_SETUP", action: "READ", allowed: true};
const session: AdminSession = {...adminSession, permissions: [permission], allowed_countries: ["IN"], capabilities: [...adminSession.capabilities, "admin.country.global"]};

function start(fetcher: ReturnType<typeof vi.fn<(url: string, init?: RequestInit) => Promise<Response>>>, current = session) {
  const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
  vi.stubGlobal("fetch", fetcher);
  render(<QueryClientProvider client={client}><MemoryRouter><Routes><Route element={<Outlet context={current}/>}><Route index element={<DataErasurePage/>}/></Route></Routes></MemoryRouter></QueryClientProvider>);
  return client;
}
afterEach(() => {vi.unstubAllGlobals();});

async function submit(value = subject) {
  const input = await screen.findByLabelText("Account identifier");
  fireEvent.change(input, {target: {value}});
  fireEvent.submit(screen.getByRole("form", {name: "Preview account erasure"}));
  return input;
}

it("uses live preview only with scoped access and fresh MFA", async () => {
  const fetcher = vi.fn(() => Promise.resolve(Response.json(workspace("IN"))));
  start(fetcher, {...session, assurance: {...session.assurance, fresh_auth: false}});
  expect(await screen.findByRole("link", {name: "Refresh verification"})).toBeVisible();
  expect(screen.queryByLabelText("Account identifier")).not.toBeInTheDocument();
  expect(fetcher).toHaveBeenCalledTimes(1);
  expect(fetcher).toHaveBeenCalledWith(`${scopePath}?jurisdiction=IN`, expect.objectContaining({cache: "no-store"}));
});

it("does not fetch the registry without Program Setup Read", () => {
  const fetcher = vi.fn(() => Promise.resolve(Response.json(workspace("IN"))));
  start(fetcher, {...session, permissions: [{...permission, allowed: false}]});
  expect(screen.getByText(/unavailable for your role/)).toBeVisible();
  expect(fetcher).not.toHaveBeenCalled();
});

it("sends the exact account only in the request body and renders partial evidence without caching it", async () => {
  const fetcher = vi.fn<(url: string, init?: RequestInit) => Promise<Response>>(url => Promise.resolve(Response.json(url.endsWith("/preview") ? preview : workspace("IN"))));
  const client = start(fetcher);
  await submit("unsafe account identifier");
  expect(screen.getByRole("alert")).toHaveTextContent("Enter the exact account identifier.");
  expect(fetcher).toHaveBeenCalledTimes(1);
  const input = await submit();
  expect(await screen.findByText("Some source observations are available.")).toBeVisible();
  expect(input).toHaveValue("");
  expect(screen.getByText(/Live sessions still observed/)).toBeVisible();
  expect(screen.getByText(/1 with a provider hold/)).toBeVisible();
  expect(screen.getByText(/does not verify older storage versions/)).toBeVisible();
  expect(screen.queryByText(subject)).not.toBeInTheDocument();
  const post = fetcher.mock.calls.at(-1);
  expect(post?.[0]).toBe(`${scopePath}/preview`);
  expect(post?.[1]).toMatchObject({method: "POST", cache: "no-store", body: JSON.stringify({jurisdiction: "IN", subject_id: subject})});
  expect(new Headers(post?.[1]?.headers).get("X-CSRF-Token")).toBe(session.csrf_token);
  expect(JSON.stringify(client.getQueryCache().getAll().map(query => query.state.data))).not.toContain("legal_hold_on");
  fireEvent.click(screen.getByRole("button", {name: "Clear preview"}));
  expect(screen.queryByRole("heading", {name: "Review results"})).not.toBeInTheDocument();
});

it("aborts a country preview when the operator switches to global records", async () => {
  let resolveOld: ((response: Response) => void) | undefined;
  const oldResponse = new Promise<Response>(resolve => {resolveOld = resolve;});
  const fetcher = vi.fn<(url: string, init?: RequestInit) => Promise<Response>>(url => {
    if (url.endsWith("/preview")) return oldResponse;
    return Promise.resolve(Response.json(workspace(url.includes("GLOBAL") ? "GLOBAL" : "IN")));
  });
  start(fetcher);
  await submit();
  const signal = fetcher.mock.calls.at(-1)?.[1]?.signal;
  fireEvent.change(screen.getByLabelText("Jurisdiction"), {target: {value: "GLOBAL"}});
  expect(signal?.aborted).toBe(true);
  await act(async () => {resolveOld?.(Response.json(preview)); await oldResponse;});
  expect(await screen.findByText(/GLOBAL · Catalog version/)).toBeVisible();
  expect(screen.queryByRole("heading", {name: "Review results"})).not.toBeInTheDocument();
  expect(screen.getByLabelText("Account identifier")).toHaveValue("");
});

it("rejects a foreign media observation and leaves the preview empty", async () => {
  const fetcher = vi.fn((url: string) => Promise.resolve(Response.json(url.endsWith("/preview") ? {...preview, media_source_assessment: {state: "OBSERVED", facts: {...media, jurisdiction: "NG"}}} : workspace("IN"))));
  start(fetcher);
  await submit();
  expect(await screen.findByRole("alert")).toHaveTextContent("The preview could not be verified.");
  expect(screen.queryByRole("heading", {name: "Private media"})).not.toBeInTheDocument();
});

function startWithVersionStorage(versionStorage: unknown, assetRows = media.inventory.asset_rows, versionNamespace?: unknown) {
  const facts = {...media, inventory: {...media.inventory, asset_rows: assetRows}, version_storage: versionStorage, version_namespace: versionNamespace};
  const fetcher = vi.fn((url: string) => Promise.resolve(Response.json(url.endsWith("/preview") ? {
    ...preview, media_source_assessment: {state: "OBSERVED", facts},
  } : workspace("IN"))));
  return start(fetcher);
}

it.each([
  {values: {...emptyVersionSample, sampled_rows: 2, with_data: 1, markers_only: 1}, labels: ["Keys with data versions", "Keys with delete markers only"]},
  {values: {...emptyVersionSample, sampled_rows: 2, observed_empty: 1, truncated: 1}, labels: ["Empty listings", "Incomplete version listings"]},
  {values: {...emptyVersionSample, sampled_rows: 2, unversioned: 1, unverified: 1}, labels: ["Keys on unversioned storage", "Unverified listings"]},
])("displays separate exact-key version observations for $labels", async ({values, labels}) => {
  const client = startWithVersionStorage({...values, object_key: "private-object-key-hidden-by-parser"});
  await submit();
  const history = await screen.findByRole("region", {name: "Historical storage versions"});
  for (const label of labels) {
    expect(within(history).getByText(label).parentElement).toHaveTextContent(`${label}1`);
  }
  expect(within(history).getByText(/sampled 2 exact object keys/)).toBeVisible();
  expect(within(history).getByText(/Physical erasure requires separate verification/)).toBeVisible();
  expect(screen.queryByText(/private-object-key-hidden-by-parser/)).not.toBeInTheDocument();
  expect(JSON.stringify(client.getQueryCache().getAll().map(query => query.state.data))).not.toContain("version_storage");
  fireEvent.click(screen.getByRole("button", {name: "Clear preview"}));
  expect(history).not.toBeInTheDocument();
});

const namespaceSample = {sampled_rows: 2, complete: 1, truncated: 0, unversioned: 0, unavailable: 1, original_data: 1,
  recorded_derivative_data: 1, additional_derivative_data: 1, delete_markers: 1, unexpected_paths: 0};

it("shows processed version facts separately from exact-key observations", async () => {
  startWithVersionStorage(emptyVersionSample, 2, namespaceSample);
  await submit();
  const observed = await screen.findByRole("region", {name: "Original and derived storage versions"});
  expect(within(observed).getByText("Records with additional derivative data").parentElement).toHaveTextContent("Records with additional derivative data1");
  expect(within(observed).getByText("Unavailable listings").parentElement).toHaveTextContent("Unavailable listings1");
  expect(screen.getByRole("region", {name: "Historical storage versions"})).toBeVisible();
  fireEvent.click(screen.getByRole("button", {name: "Clear preview"}));
  expect(observed).not.toBeInTheDocument();
});

it.each([{original_data: 2}, {unavailable: 0}, {unexpected_paths: undefined}, {object_key: "private-scratch-key"}])(
  "rejects malformed processed version evidence %o", async change => {
    startWithVersionStorage(undefined, 2, {...namespaceSample, ...change});
    await submit();
    expect(await screen.findByRole("alert")).toHaveTextContent("The preview could not be verified.");
    expect(screen.queryByRole("region", {name: "Original and derived storage versions"})).not.toBeInTheDocument();
  },
);

it("keeps a zero-key sample distinct from an empty provider listing", async () => {
  startWithVersionStorage(emptyVersionSample);
  await submit();
  const history = await screen.findByRole("region", {name: "Historical storage versions"});
  expect(within(history).getByText("No exact object keys were sampled for version history.")).toBeVisible();
  expect(within(history).queryByText("Empty listings")).not.toBeInTheDocument();
});

it.each([
  {name: "a sample above the limit", versionStorage: {...emptyVersionSample, sampled_rows: 3, with_data: 2, observed_empty: 1}, assetRows: 4},
  {name: "inconsistent outcome counts", versionStorage: {...emptyVersionSample, sampled_rows: 2, observed_empty: 1}, assetRows: 2},
  {name: "more samples than inventory rows", versionStorage: {...emptyVersionSample, sampled_rows: 2, with_data: 2}, assetRows: 1},
  {name: "a fractional count", versionStorage: {...emptyVersionSample, sampled_rows: 1, with_data: 0.5, unverified: 0.5}, assetRows: 2},
  {name: "a missing outcome count", versionStorage: {...emptyVersionSample, unverified: undefined}, assetRows: 2},
])("rejects historical version facts with $name", async ({versionStorage, assetRows}) => {
  startWithVersionStorage(versionStorage, assetRows);
  await submit();
  expect(await screen.findByRole("alert")).toHaveTextContent("The preview could not be verified.");
  expect(screen.queryByRole("region", {name: "Historical storage versions"})).not.toBeInTheDocument();
});

const notificationPolicy = {
  catalog_fingerprint: "e".repeat(64), evidence_id: "10000000-0000-4000-8000-000000000001",
  rules: [{field_id: "notification.preferences", trigger: "EFFECTIVE_ACCOUNT_DELETION", decision: "ERASE"}],
} satisfies NonNullable<ErasureWorkspace["policy"]>;
const notificationWorkspace = {
  jurisdiction: "GLOBAL", catalog_version: 1, catalog_fingerprint: notificationPolicy.catalog_fingerprint,
  fields: [{id: "notification.preferences", owner: "notification", physical_scope: "TENANT_ACCOUNT_GLOBAL",
    classification: "CONFIDENTIAL_PREFERENCES", required_checks: ["ACCOUNT_DELETION", "HOLD"], authority_protected: false}],
  revision: 2, policy_active: true, evidence_reference_current: true, policy: notificationPolicy,
  execution_enabled: false, notification_preference_erasure_enabled: true,
} satisfies ErasureWorkspace;
const publisher: AdminSession = {...session, permissions: [permission, {...permission, action: "PUBLISH"}]};

it("offers account-wide records to an India-only publisher", async () => {
  const actor = {...publisher, allowed_countries: ["IN"]};
  expect(canManageErasure(actor, "ERASE_NOTIFICATION_PREFERENCES")).toBe(true);
  const fetcher = vi.fn((url: string) => Promise.resolve(Response.json(url.includes("GLOBAL") ? notificationWorkspace : workspace("IN"))));
  start(fetcher, actor);
  await screen.findByText(/IN · Catalog version/);
  expect(screen.getByRole("option", {name: "Account-wide records"})).toBeVisible();
  fireEvent.change(screen.getByLabelText("Jurisdiction"), {target: {value: "GLOBAL"}});
  expect(await screen.findByRole("form", {name: "Request notification preference erasure"})).toBeVisible();
});

it("keeps account-wide records unavailable in a foreign selected country", async () => {
  const actor = {...publisher, selected_country: "NG", allowed_countries: ["NG"]};
  expect(canManageErasure(actor, "ERASE_NOTIFICATION_PREFERENCES")).toBe(false);
  const fetcher = vi.fn(() => Promise.resolve(Response.json(workspace("NG"))));
  start(fetcher, actor);
  await screen.findByText(/NG · Catalog version/);
  expect(screen.queryByLabelText("Jurisdiction")).not.toBeInTheDocument();
  expect(fetcher.mock.calls).toHaveLength(1);
});

it.each([
  {name: "execution is disabled", registry: {...notificationWorkspace, notification_preference_erasure_enabled: false}, actor: publisher},
  {name: "policy is inactive", registry: {...notificationWorkspace, policy_active: false}, actor: publisher},
  {name: "evidence is stale", registry: {...notificationWorkspace, evidence_reference_current: false}, actor: publisher},
  {name: "catalog fingerprints differ", registry: {...notificationWorkspace, catalog_fingerprint: "f".repeat(64)}, actor: publisher},
  {name: "policy requires retention", registry: {...notificationWorkspace, policy: {...notificationPolicy,
    rules: [{...notificationPolicy.rules[0], decision: "RETAIN"}]}}, actor: publisher},
  {name: "publisher permission is absent", registry: notificationWorkspace, actor: session},
  {name: "MFA is stale", registry: notificationWorkspace, actor: {...publisher, assurance: {...publisher.assurance, fresh_auth: false}}},
])("does not offer a notification erasure request when $name", async ({registry, actor}) => {
  const fetcher = vi.fn((url: string) => Promise.resolve(Response.json(url.includes("GLOBAL") ? registry : workspace("IN"))));
  const client = start(fetcher, actor);
  await screen.findByText(/IN · Catalog version/);
  fireEvent.change(screen.getByLabelText("Jurisdiction"), {target: {value: "GLOBAL"}});
  await screen.findByText(/GLOBAL · Catalog version/);
  expect(screen.queryByRole("form", {name: "Request notification preference erasure"})).not.toBeInTheDocument();
  expect(client.getMutationCache().getAll()).toHaveLength(0);
  expect(fetcher.mock.calls.every(([url]) => url.startsWith(scopePath))).toBe(true);
});

it("fails closed on an erase rule for a different field", async () => {
  const registry = {...notificationWorkspace, policy: {...notificationPolicy,
    rules: [{...notificationPolicy.rules[0], field_id: "identity.profile"}]}};
  start(vi.fn((url: string) => Promise.resolve(Response.json(url.includes("GLOBAL") ? registry : workspace("IN")))), publisher);
  await screen.findByText(/IN · Catalog version/);
  fireEvent.change(screen.getByLabelText("Jurisdiction"), {target: {value: "GLOBAL"}});
  expect(await screen.findByRole("alert")).toHaveTextContent("The registry could not be verified.");
  expect(screen.queryByRole("form", {name: "Request notification preference erasure"})).not.toBeInTheDocument();
});

const readyDocumentWorkspace = {
  ...workspace("IN"), jurisdiction: "IN", fields: [{...field, physical_scope: "TENANT_COUNTRY"}], execution_enabled: false,
  revision: 2, policy_active: true, evidence_reference_current: true, private_media_erasure_enabled: true,
  ready_identity_document_erasure_enabled: true, policy: {...notificationPolicy,
    rules: [{field_id: field.id, trigger: "EFFECTIVE_ACCOUNT_DELETION", decision: "ERASE", retention_days: 30}]},
} satisfies ErasureWorkspace;
const privateMediaRequestTitle = "Request private media version erasure";
const readyIdentityRequestTitle = "Request ready identity document version erasure";
const unusedSignatureRequestTitle = "Request unused delivery signature version erasure";
const boundSignatureRequestTitle = "Request storage-bound delivery signature erasure";

function requestPrivateMedia(form: HTMLElement, account = subject, reason = "Reviewed owner erasure eligibility", confirmScope = true) {
  const fields = within(form);
  fireEvent.change(fields.getByLabelText("Account identifier for erasure"), {target: {value: account}});
  fireEvent.change(fields.getByLabelText("Approval reason"), {target: {value: reason}});
  if (confirmScope) fireEvent.click(fields.getByRole("checkbox"));
  fireEvent.submit(form);
}

it("requests ready-document erasure with the exact governed terms and verifies the receipt", async () => {
  const requests: AdminOperationInput[] = [];
  const fetcher = vi.fn<(url: string, init?: RequestInit) => Promise<Response>>((url, init) => {
    if (url !== "/admin/api/v1/operations") return Promise.resolve(Response.json(readyDocumentWorkspace));
    if (typeof init?.body !== "string") throw new Error("Expected a JSON operation body");
    const command = JSON.parse(init.body) as AdminOperationInput;
    requests.push(command);
    return Promise.resolve(Response.json({...operationPage.changes[0], country: "IN", risk: "HIGH",
      status: "PENDING_APPROVAL", requested_by: publisher.subject_id,
      command: {...command, correlation_id: new Headers(init.headers).get("X-Correlation-ID")}}));
  });
  start(fetcher, publisher);
  const form = await screen.findByRole("form", {name: readyIdentityRequestTitle});
  expect(screen.getByText(/no retained vendor or rider references/)).toBeVisible();
  const readySection = screen.getByRole("region", {name: readyIdentityRequestTitle});
  expect(within(readySection).getByText("Approved minimum retention is 30 days.")).toBeVisible();
  requestPrivateMedia(form, "unsafe account id", "Reviewed retention", false);
  expect(within(form).getByRole("alert")).toHaveTextContent("Enter the exact account identifier.");
  requestPrivateMedia(form, subject, "short", false);
  expect(within(form).getByRole("alert")).toHaveTextContent("confirm the scope");
  requestPrivateMedia(form);
  expect(await within(form).findByText(/submitted for independent approval/)).toBeVisible();
  expect(within(form).queryByLabelText("Account identifier for erasure")).not.toBeInTheDocument();
  expect(requests).toEqual([{domain: "POLICY", action: "ERASE_READY_IDENTITY_DOCUMENT_VERSIONS", target_id: subject,
    reason: "Reviewed owner erasure eligibility", payload: {jurisdiction: "IN", expected_revision: 2, evidence_id: notificationPolicy.evidence_id}}]);
});

it("offers the unused signature request only in its enabled, current country workspace", async () => {
  const registry = {...readyDocumentWorkspace, unused_delivery_signature_erasure_enabled: true};
  const fetcher = vi.fn((url: string) => Promise.resolve(Response.json(url.includes("GLOBAL")
    ? {...registry, jurisdiction: "GLOBAL"} : registry)));
  start(fetcher, publisher);
  expect(await screen.findByRole("form", {name: unusedSignatureRequestTitle})).toBeVisible();
  fireEvent.change(screen.getByLabelText("Jurisdiction"), {target: {value: "GLOBAL"}});
  await screen.findByText(/GLOBAL · Catalog version/);
  expect(screen.queryByRole("form", {name: unusedSignatureRequestTitle})).not.toBeInTheDocument();
  expect(fetcher.mock.calls.every(([url]) => url.startsWith(scopePath))).toBe(true);
});

it("submits the separately approved unused signature action with exact rider and policy terms", async () => {
  const requests: {command: AdminOperationInput; csrf: string | null}[] = [];
  const fetcher = vi.fn<(url: string, init?: RequestInit) => Promise<Response>>((url, init) => {
    if (url !== "/admin/api/v1/operations") return Promise.resolve(Response.json({...readyDocumentWorkspace, unused_delivery_signature_erasure_enabled: true}));
    if (typeof init?.body !== "string") throw new Error("Expected a JSON operation body");
    const command = JSON.parse(init.body) as AdminOperationInput;
    const headers = new Headers(init.headers);
    requests.push({command, csrf: headers.get("X-CSRF-Token")});
    return Promise.resolve(Response.json({...operationPage.changes[0], country: "IN", risk: "HIGH",
      status: "PENDING_APPROVAL", requested_by: publisher.subject_id,
      command: {...command, correlation_id: headers.get("X-Correlation-ID")}}));
  });
  start(fetcher, publisher);
  const form = await screen.findByRole("form", {name: unusedSignatureRequestTitle});
  expect(screen.getByText(/Required delivery evidence is retained/)).toBeVisible();
  requestPrivateMedia(form, "00000000-0000-0000-0000-000000000000", undefined, false);
  expect(within(form).getByRole("alert")).toHaveTextContent("Enter the exact account identifier.");
  const rider = "10000000-0000-4000-8000-000000000005";
  requestPrivateMedia(form, rider);
  expect(await within(form).findByText(/submitted for independent approval/)).toBeVisible();
  expect(requests).toEqual([{command: {domain: "POLICY", action: unusedDeliverySignatureErasureAction, target_id: rider,
    reason: "Reviewed owner erasure eligibility", payload: {jurisdiction: "IN", expected_revision: 2, evidence_id: notificationPolicy.evidence_id}}, csrf: publisher.csrf_token}]);
});

it("offers bound signature erasure only with its separate flag and in the selected country", async () => {
  const registry = {...readyDocumentWorkspace, bound_delivery_signature_erasure_enabled: true};
  start(vi.fn((url: string) => Promise.resolve(Response.json(url.includes("GLOBAL")
    ? {...registry, jurisdiction: "GLOBAL"} : registry))), publisher);
  expect(await screen.findByRole("form", {name: boundSignatureRequestTitle})).toBeVisible();
  expect(screen.queryByRole("form", {name: unusedSignatureRequestTitle})).not.toBeInTheDocument();
  fireEvent.change(screen.getByLabelText("Jurisdiction"), {target: {value: "GLOBAL"}});
  await screen.findByText(/GLOBAL · Catalog version/);
  expect(screen.queryByRole("form", {name: boundSignatureRequestTitle})).not.toBeInTheDocument();
});

it("matches both exact bound storage terms on acknowledgement and retries the original submission", async () => {
  const requests: {command: AdminOperationInput; correlation: string | null; csrf: string | null}[] = [];
  const generation = "a0000000-0000-4000-8000-000000000003";
  const fingerprint = "a".repeat(64);
  const rider = "10000000-0000-4000-8000-000000000005";
  const fetcher = vi.fn<(url: string, init?: RequestInit) => Promise<Response>>((url, init) => {
    if (url !== "/admin/api/v1/operations") return Promise.resolve(Response.json({...readyDocumentWorkspace, bound_delivery_signature_erasure_enabled: true}));
    if (typeof init?.body !== "string") throw new Error("Expected a JSON operation body");
    const command = JSON.parse(init.body) as AdminOperationInput;
    const headers = new Headers(init.headers);
    const correlation = headers.get("X-Correlation-ID");
    requests.push({command, correlation, csrf: headers.get("X-CSRF-Token")});
    const payload = requests.length === 1 ? {...command.payload, namespace_id: "a0000000-0000-4000-8000-000000000004"} :
      requests.length === 2 ? {...command.payload, descriptor_sha256: "b".repeat(64)} : command.payload;
    return Promise.resolve(Response.json({...operationPage.changes[0], country: "IN", risk: "HIGH", status: "PENDING_APPROVAL",
      requested_by: publisher.subject_id, command: {...command, payload, correlation_id: correlation}}));
  });
  start(fetcher, publisher);
  const form = await screen.findByRole("form", {name: boundSignatureRequestTitle});
  const fields = within(form);
  fireEvent.change(fields.getByLabelText("Storage generation ID"), {target: {value: generation.toUpperCase()}});
  fireEvent.change(fields.getByLabelText("Storage descriptor SHA-256"), {target: {value: fingerprint}});
  requestPrivateMedia(form, rider);
  expect(fields.getByRole("alert")).toHaveTextContent("Enter the exact storage generation ID and lowercase SHA-256 fingerprint.");
  fireEvent.change(fields.getByLabelText("Storage generation ID"), {target: {value: generation}});
  fireEvent.change(fields.getByLabelText("Storage descriptor SHA-256"), {target: {value: fingerprint.toUpperCase()}});
  fireEvent.submit(form);
  expect(fields.getByRole("alert")).toHaveTextContent("Enter the exact storage generation ID and lowercase SHA-256 fingerprint.");
  expect(requests).toHaveLength(0);
  fireEvent.change(fields.getByLabelText("Storage descriptor SHA-256"), {target: {value: fingerprint}});
  fireEvent.submit(form);
  expect(await fields.findByText(/request outcome could not be confirmed/)).toBeVisible();
  expect(fields.getByLabelText("Storage generation ID")).toBeDisabled();
  expect(fields.getByLabelText("Storage descriptor SHA-256")).toHaveValue("");
  fireEvent.submit(form);
  expect(await fields.findByText(/request outcome could not be confirmed/)).toBeVisible();
  fireEvent.submit(form);
  expect(await fields.findByText(/submitted for independent approval/)).toBeVisible();
  expect(requests[0]?.command).toEqual({domain: "POLICY", action: boundDeliverySignatureErasureAction, target_id: rider,
    reason: "Reviewed owner erasure eligibility", payload: {jurisdiction: "IN", expected_revision: 2, evidence_id: notificationPolicy.evidence_id,
      namespace_id: generation, descriptor_sha256: fingerprint}});
  expect(requests[0]?.csrf).toBe(publisher.csrf_token);
  expect(requests[0]?.correlation).toMatch(/^admin-web-/);
  expect(requests).toEqual([requests[0], requests[0], requests[0]]);
});

it.each([
  {action: boundSignatureRecoveryAction, flag: "bound_signature_restore_recovery_enabled", title: "Request delivery signature restore recovery", fields: signatureRecoveryFields},
  {action: boundPhotoRecoveryAction, flag: "bound_photo_restore_recovery_enabled", title: "Request delivery photo restore recovery", fields: photoRecoveryFields},
])("prepares only the exact $action incident and replays unchanged after a mismatched acknowledgement", async ({action, flag, title, fields: recoveryFields}) => {
  const requests: {command: AdminOperationInput; correlation: string | null}[] = [];
  const rider = "10000000-0000-4000-8000-000000000005";
  const storage = {namespace_id: "a0000000-0000-4000-8000-000000000003", descriptor_sha256: "a".repeat(64)};
  const incident = {restore_id: "b0000000-0000-4000-8000-000000000003", source_generation: 19,
    source_checkpoint_sha256: "b".repeat(64), source_inventory_sha256: "c".repeat(64), asset_id: "d0000000-0000-4000-8000-000000000003",
    anchor_sha256: "d".repeat(64), prior_pending_sha256: "e".repeat(64)};
  const fetcher = vi.fn<(url: string, init?: RequestInit) => Promise<Response>>((url, init) => {
    if (url !== "/admin/api/v1/operations") return Promise.resolve(Response.json({...readyDocumentWorkspace, [flag]: true}));
    if (typeof init?.body !== "string") throw new Error("Expected JSON");
    const command = JSON.parse(init.body) as AdminOperationInput;
    const correlation = new Headers(init.headers).get("X-Correlation-ID");
    requests.push({command, correlation});
    const payload = requests.length === 1 ? {...command.payload, prior_pending_sha256: "f".repeat(64)} : command.payload;
    return Promise.resolve(Response.json({...operationPage.changes[0], country: "IN", risk: "HIGH", status: "PENDING_APPROVAL",
      requested_by: publisher.subject_id, command: {...command, payload, correlation_id: correlation}}));
  });
  start(fetcher, publisher);
  const form = await screen.findByRole("form", {name: title});
  const fields = within(form);
  expect(screen.queryByRole("form", {name: boundSignatureRequestTitle})).not.toBeInTheDocument();
  fireEvent.change(fields.getByLabelText("Storage generation ID"), {target: {value: storage.namespace_id}});
  fireEvent.change(fields.getByLabelText("Storage descriptor SHA-256"), {target: {value: storage.descriptor_sha256}});
  for (const [key, label] of recoveryFields) fireEvent.change(fields.getByLabelText(label), {target: {value: String(incident[key])}});
  fireEvent.change(fields.getByLabelText("Source checkpoint generation"), {target: {value: "19.5"}});
  requestPrivateMedia(form, rider);
  expect(fields.getByRole("alert")).toHaveTextContent(/exact restore incident/);
  expect(requests).toHaveLength(0);
  fireEvent.change(fields.getByLabelText("Source checkpoint generation"), {target: {value: "19"}});
  fireEvent.submit(form);
  expect(await fields.findByText(/outcome could not be confirmed/)).toBeVisible();
  fireEvent.submit(form);
  expect(await fields.findByText(/submitted for independent approval/)).toBeVisible();
  expect(requests).toEqual([requests[0], requests[0]]);
  expect(requests[0]?.command).toEqual({domain: "POLICY", action, target_id: rider,
    reason: "Reviewed owner erasure eligibility", payload: {jurisdiction: "IN", expected_revision: 2, evidence_id: notificationPolicy.evidence_id, ...storage, ...incident}});
});

it("retries the exact original proposal after a mismatched acknowledgement", async () => {
  const requests: {body: string; correlation: string | null}[] = [];
  start(vi.fn<(url: string, init?: RequestInit) => Promise<Response>>((url, init) => {
    if (url !== "/admin/api/v1/operations") return Promise.resolve(Response.json({...readyDocumentWorkspace, ready_identity_document_erasure_enabled: undefined}));
    if (typeof init?.body !== "string") throw new Error("Expected a JSON operation body");
    const body = init.body;
    const correlation = new Headers(init.headers).get("X-Correlation-ID");
    requests.push({body, correlation});
    const command = JSON.parse(body) as AdminOperationInput;
    return Promise.resolve(Response.json({...operationPage.changes[0], country: "IN", risk: "HIGH",
      status: "EXECUTED", requested_by: publisher.subject_id,
      command: {...command, correlation_id: correlation, target_id: requests.length === 1 ? "unexpected-subject" : command.target_id}}));
  }), publisher);
  const form = await screen.findByRole("form", {name: privateMediaRequestTitle});
  expect(screen.getByText(/initial identity document uploads and uploads that expired before scanning/)).toBeVisible();
  expect(screen.queryByRole("form", {name: readyIdentityRequestTitle})).not.toBeInTheDocument();
  expect(screen.queryByRole("form", {name: unusedSignatureRequestTitle})).not.toBeInTheDocument();
  expect(screen.queryByRole("form", {name: boundSignatureRequestTitle})).not.toBeInTheDocument();
  expect(screen.queryByRole("form", {name: "Request delivery signature restore recovery"})).not.toBeInTheDocument();
  requestPrivateMedia(form);
  expect(await within(form).findByRole("alert")).toHaveTextContent("The request outcome could not be confirmed.");
  expect(within(form).getByLabelText("Account identifier for erasure")).toBeDisabled();
  fireEvent.submit(form);
  expect(await within(form).findByText(/already has a decision/)).toBeVisible();
  expect(requests).toHaveLength(2);
  expect(requests[1]).toEqual(requests[0]);
});

it("clears the proposal after a definitive rejection and refreshes authority", async () => {
  const fetcher = vi.fn((url: string) => Promise.resolve(url === "/admin/api/v1/operations"
    ? Response.json({}, {status: 403}) : Response.json(readyDocumentWorkspace)));
  start(fetcher, publisher);
  const form = await screen.findByRole("form", {name: privateMediaRequestTitle});
  requestPrivateMedia(form);
  expect(await within(form).findByRole("alert")).toHaveTextContent("The request was declined.");
  expect(within(form).getByLabelText("Account identifier for erasure")).toBeEnabled();
  expect(within(form).queryByRole("button", {name: "Retry original erasure request"})).not.toBeInTheDocument();
  expect(fetcher.mock.calls.filter(([url]) => url.startsWith(scopePath))).toHaveLength(2);
});

it.each([
  {status: 404, text: "The erasure registry is disabled in this environment."},
  {status: 403, text: "You do not have access to this jurisdiction."},
  {status: 503, text: "The registry could not be verified. Refresh to try again."},
])("distinguishes registry response $status and only offers refresh for an outage", async ({status, text}) => {
  const fetcher = vi.fn().mockResolvedValueOnce(Response.json({}, {status})).mockResolvedValueOnce(Response.json(workspace("IN")));
  start(fetcher);
  expect(await screen.findByRole("alert")).toHaveTextContent(text);
  if (status === 503) {
    fireEvent.click(screen.getByRole("button", {name: "Refresh registry"}));
    expect(await screen.findByLabelText("Account identifier")).toBeEnabled();
  } else {
    expect(screen.queryByRole("button", {name: "Refresh registry"})).not.toBeInTheDocument();
  }
});

it("keeps a zero sample distinct from a complete provider listing", async () => {
  const facts = {...media, version_namespace: {sampled_rows: 0, complete: 0, truncated: 0, unversioned: 0,
    unavailable: 0, original_data: 0, recorded_derivative_data: 0, additional_derivative_data: 0, delete_markers: 0, unexpected_paths: 0}};
  const fetcher = vi.fn((url: string) => Promise.resolve(Response.json(url.endsWith("/preview") ? {
    ...preview, identity_source_assessment: {state: "NOT_FOUND"}, media_source_assessment: {state: "OBSERVED", facts},
  } : workspace("IN"))));
  start(fetcher);
  await submit();
  expect(await screen.findByText("No asset namespaces were sampled.")).toBeVisible();
  expect(screen.getByText("No matching identity record was available in this scope.")).toBeVisible();
  expect(screen.queryByText("Complete provider listings")).not.toBeInTheDocument();
});

it("loads exact erasure status without caching and rejects invalid owner evidence", async () => {
  const fetcher = vi.fn().mockResolvedValueOnce(Response.json({status: "VERIFIED"}))
    .mockResolvedValueOnce(Response.json({status: "ERASED_RETAINING_HISTORY"})).mockResolvedValueOnce(Response.json({status: "SUCCESS"}))
    .mockResolvedValueOnce(Response.json({status: "BLOCKED"})).mockResolvedValueOnce(Response.json({status: "QUEUED"}))
    .mockResolvedValueOnce(Response.json({status: "PREPARED"})).mockResolvedValueOnce(Response.json({status: "VERIFIED"}));
  vi.stubGlobal("fetch", fetcher);
  const {signal} = new AbortController();
  await expect(getMediaErasureStatus("change-id", signal, privateMediaErasureAction)).resolves.toEqual({status: "VERIFIED"});
  await expect(getAddressErasureStatus("change-id", signal)).resolves.toEqual({status: "ERASED_RETAINING_HISTORY"});
  await expect(getMediaErasureStatus("wrong-status", signal, privateMediaErasureAction)).rejects.toThrow();
  await expect(getMediaErasureStatus("signature-id", signal, unusedDeliverySignatureErasureAction)).resolves.toEqual({status: "BLOCKED"});
  await expect(getMediaErasureStatus("bound-id", signal, boundDeliverySignatureErasureAction)).resolves.toEqual({status: "QUEUED"});
  await expect(getSignatureRecoveryStatus("prepared-id", signal)).resolves.toEqual({status: "PREPARED"});
  await expect(getSignatureRecoveryStatus("wrong-recovery-status", signal)).rejects.toThrow();
  expect(fetcher.mock.calls[0]).toEqual([`${scopePath}/media-jobs/change-id`, expect.objectContaining({signal, cache: "no-store"})]);
  expect(fetcher.mock.calls[1]).toEqual([`${scopePath}/address-receipts/change-id`, expect.objectContaining({signal, cache: "no-store"})]);
  expect(fetcher.mock.calls[3]).toEqual([`${scopePath}/unused-signature-jobs/signature-id`, expect.objectContaining({signal, cache: "no-store"})]);
  expect(fetcher.mock.calls[4]).toEqual([`${scopePath}/bound-signature-jobs/bound-id`, expect.objectContaining({signal, cache: "no-store"})]);
  expect(fetcher.mock.calls[5]).toEqual([`${scopePath}/bound-signature-recoveries/prepared-id`, expect.objectContaining({signal, cache: "no-store"})]);
});

const photoPayload = {
  jurisdiction: "IN", expected_revision: 2, evidence_id: notificationPolicy.evidence_id,
  task_id: "10000000-0000-4000-8000-000000000011", order_id: "10000000-0000-4000-8000-000000000012",
  customer_id: "10000000-0000-4000-8000-000000000013", used_photo_id: "10000000-0000-4000-8000-000000000014",
  asset_id: "10000000-0000-4000-8000-000000000015", expected_asset_revision: 3,
};
const photoTitle = "Request unused delivery photo reservation";

it.each([
  {name: "its flag is off", registry: {...readyDocumentWorkspace, unused_delivery_photo_tombstone_enabled: false}, actor: publisher},
  {name: "the private-media parent is off", registry: {...readyDocumentWorkspace, unused_delivery_photo_tombstone_enabled: true, private_media_erasure_enabled: false}, actor: publisher},
  {name: "the selected country is foreign", registry: {...readyDocumentWorkspace, jurisdiction: "NG", unused_delivery_photo_tombstone_enabled: true}, actor: {...publisher, selected_country: "NG"}},
])("hides unused-photo reservation when $name", async ({registry, actor}) => {
  start(vi.fn(() => Promise.resolve(Response.json(registry))), actor);
  await screen.findByText(/Catalog version/);
  expect(screen.queryByRole("form", {name: photoTitle})).not.toBeInTheDocument();
});

it("submits one exact unused-photo scope and retains it through an uncertain reply", async () => {
  const requests: {body: string; correlation: string | null}[] = [];
  const fetcher = vi.fn<(url: string, init?: RequestInit) => Promise<Response>>((url, init) => {
    if (url !== "/admin/api/v1/operations") return Promise.resolve(Response.json({...readyDocumentWorkspace, unused_delivery_photo_tombstone_enabled: true}));
    if (typeof init?.body !== "string") throw new Error("Expected an operation body");
    const headers = new Headers(init.headers);
    requests.push({body: init.body, correlation: headers.get("X-Correlation-ID")});
    if (requests.length === 1) return Promise.reject(new Error("Lost response"));
    const command = JSON.parse(init.body) as AdminOperationInput;
    return Promise.resolve(Response.json({...operationPage.changes[0], country: "IN", risk: "HIGH",
      status: "PENDING_APPROVAL", requested_by: publisher.subject_id,
      command: {...command, correlation_id: headers.get("X-Correlation-ID")}}));
  });
  start(fetcher, publisher);
  const form = await screen.findByRole("form", {name: photoTitle});
  const fields = within(form);
  const rider = "10000000-0000-4000-8000-000000000016";
  requestPrivateMedia(form, rider, undefined, false);
  expect(fields.getByRole("alert")).toHaveTextContent("two different photo identifiers");
  expect(requests).toHaveLength(0);
  for (const [key, label] of deliveryPhotoFields) fireEvent.change(fields.getByLabelText(label), {target: {value: photoPayload[key]}});
  fireEvent.click(fields.getByRole("checkbox"));
  fireEvent.submit(form);
  expect(await fields.findByRole("alert")).toHaveTextContent("outcome could not be confirmed");
  for (const [, label] of deliveryPhotoFields) expect(fields.getByLabelText(label)).toBeDisabled();
  fireEvent.click(fields.getByRole("button", {name: "Retry original erasure request"}));
  expect(await fields.findByRole("status")).toHaveTextContent("submitted for independent approval");
  expect(requests).toHaveLength(2);
  expect(requests[1]).toEqual(requests[0]);
  const first = requests[0];
  if (!first) throw new Error("Expected the original proposal");
  expect(JSON.parse(first.body)).toEqual({domain: "POLICY", action: unusedDeliveryPhotoTombstoneAction,
    target_id: rider, reason: "Reviewed owner erasure eligibility", payload: photoPayload});
});

it.each([
  {jurisdiction: "NG"}, {jurisdiction: "GLOBAL"}, {expected_revision: Number.MAX_SAFE_INTEGER + 1},
  {asset_id: photoPayload.used_photo_id}, {expected_asset_revision: 4}, {customer_id: null},
  {evidence_id: "00000000-0000-0000-0000-000000000000"}, {namespace_id: photoPayload.asset_id},
])("rejects an altered unused-photo scope %j", change => {
  expect(parseUnusedDeliveryPhotoPayload({...photoPayload, ...change})).toBeUndefined();
});

it("loads only a scoped logical photo receipt and rejects physical-deletion claims", async () => {
  const fetcher = vi.fn().mockResolvedValueOnce(Response.json({status: "PROVIDER_PROOF_REQUIRED"}))
    .mockResolvedValueOnce(Response.json({status: "VERIFIED"}));
  vi.stubGlobal("fetch", fetcher);
  const {signal} = new AbortController();
  await expect(getDeliveryPhotoTombstoneStatus("change-photo", signal)).resolves.toEqual({status: "PROVIDER_PROOF_REQUIRED"});
  await expect(getDeliveryPhotoTombstoneStatus("change-photo", signal)).rejects.toThrow();
  expect(fetcher.mock.calls[0]).toEqual([`${scopePath}/unused-photo-tombstones/change-photo`, expect.objectContaining({signal, cache: "no-store"})]);
});


const boundPhotoPayload = {...photoPayload, expected_asset_revision: 4,
  namespace_id: "10000000-0000-4000-8000-000000000017", descriptor_sha256: "d".repeat(64),
  reservation_change_id: `change-${"c".repeat(64)}`};
const boundPhotoTitle = "Request delivery photo storage erasure";
it.each([
  {name: "only the logical reservation is enabled", registry: {...readyDocumentWorkspace, unused_delivery_photo_tombstone_enabled: true}, actor: publisher},
  {name: "the private-media parent is off", registry: {...readyDocumentWorkspace, bound_delivery_photo_erasure_enabled: true, private_media_erasure_enabled: false}, actor: publisher},
  {name: "the country is foreign", registry: {...readyDocumentWorkspace, jurisdiction: "NG", bound_delivery_photo_erasure_enabled: true}, actor: {...publisher, selected_country: "NG"}},
])("hides physical-photo deletion when $name", async ({registry, actor}) => {
  start(vi.fn(() => Promise.resolve(Response.json(registry))), actor);
  await screen.findByText(/Catalog version/);
  expect(screen.queryByRole("form", {name: boundPhotoTitle})).not.toBeInTheDocument();
});
it("recovers the exact physical photo proposal with its reservation and storage binding", async () => {
  const requests: {body: string; correlation: string | null}[] = [];
  const fetcher = vi.fn<(url: string, init?: RequestInit) => Promise<Response>>((url, init) => {
    if (url !== "/admin/api/v1/operations") return Promise.resolve(Response.json({...readyDocumentWorkspace, bound_delivery_photo_erasure_enabled: true}));
    if (typeof init?.body !== "string") throw new Error("Expected an operation body");
    const headers = new Headers(init.headers);
    requests.push({body: init.body, correlation: headers.get("X-Correlation-ID")});
    if (requests.length === 1) return Promise.reject(new Error("Lost physical proposal reply"));
    const command = JSON.parse(init.body) as AdminOperationInput;
    return Promise.resolve(Response.json({...operationPage.changes[0], country: "IN", risk: "HIGH", status: "PENDING_APPROVAL",
      requested_by: publisher.subject_id, command: {...command, correlation_id: headers.get("X-Correlation-ID")}}));
  });
  start(fetcher, publisher);
  const form = await screen.findByRole("form", {name: boundPhotoTitle});
  const fields = within(form);
  const rider = "10000000-0000-4000-8000-000000000016";
  requestPrivateMedia(form, rider, undefined, false);
  expect(fields.getByRole("alert")).toHaveTextContent("photo reservation");
  for (const [key,label] of deliveryPhotoFields) fireEvent.change(fields.getByLabelText(label), {target:{value:boundPhotoPayload[key]}});
  for (const [label,value] of [["Existing photo reservation ID",boundPhotoPayload.reservation_change_id],["Storage generation ID",boundPhotoPayload.namespace_id],["Storage descriptor SHA-256",boundPhotoPayload.descriptor_sha256]]) fireEvent.change(fields.getByLabelText(label ?? ""),{target:{value}});
  fireEvent.click(fields.getByRole("checkbox"));fireEvent.submit(form);
  expect(await fields.findByRole("alert")).toHaveTextContent("outcome could not be confirmed");
  expect(fields.getByLabelText("Existing photo reservation ID")).toBeDisabled();
  fireEvent.click(fields.getByRole("button",{name:"Retry original erasure request"}));
  expect(await fields.findByRole("status")).toHaveTextContent("submitted for independent approval");
  expect(requests).toHaveLength(2);expect(requests[1]).toEqual(requests[0]);
  expect(JSON.parse(requests[0]?.body ?? "{}")).toEqual({domain:"POLICY",action:boundDeliveryPhotoErasureAction,target_id:rider,reason:"Reviewed owner erasure eligibility",payload:boundPhotoPayload});
});
it.each([
  {jurisdiction:"NG"},{jurisdiction:"GLOBAL"},{expected_revision:Number.MAX_SAFE_INTEGER+1},{expected_asset_revision:3},
  {reservation_change_id:"not-a-change"},{descriptor_sha256:"0".repeat(64)},{namespace_id:"00000000-0000-0000-0000-000000000000"},
  {asset_id:photoPayload.used_photo_id},{extra:true},
])("rejects an altered physical-photo scope %j", change => {
  expect(parseBoundDeliveryPhotoPayload({...boundPhotoPayload,...change})).toBeUndefined();
});
it("loads physical photo progress from its separate scoped job route",async()=>{
  const fetcher=vi.fn().mockResolvedValueOnce(Response.json({status:"QUEUED"})).mockResolvedValueOnce(Response.json({status:"VERIFIED"})).mockResolvedValueOnce(Response.json({status:"PROVIDER_PROOF_REQUIRED"}));
  vi.stubGlobal("fetch",fetcher);const {signal}=new AbortController();
  await expect(getMediaErasureStatus("photo-job",signal,boundDeliveryPhotoErasureAction)).resolves.toEqual({status:"QUEUED"});
  await expect(getMediaErasureStatus("photo-job",signal,boundDeliveryPhotoErasureAction)).resolves.toEqual({status:"VERIFIED"});
  await expect(getMediaErasureStatus("photo-job",signal,boundDeliveryPhotoErasureAction)).rejects.toThrow();
  expect(fetcher.mock.calls[0]).toEqual([`${scopePath}/bound-photo-jobs/photo-job`,expect.objectContaining({signal,cache:"no-store"})]);
});

it.each([
  {name: "its independent flag is off", registry: {...readyDocumentWorkspace, bound_photo_restore_recovery_enabled: false}, actor: publisher},
  {name: "private media is paused", registry: {...readyDocumentWorkspace, bound_photo_restore_recovery_enabled: true, private_media_erasure_enabled: false}, actor: publisher},
  {name: "the selected country is foreign", registry: {...readyDocumentWorkspace, jurisdiction: "NG", bound_photo_restore_recovery_enabled: true}, actor: {...publisher, selected_country: "NG"}},
])("hides fresh photo recovery when $name", async ({registry, actor}) => {
  start(vi.fn<(url: string, init?: RequestInit) => Promise<Response>>(() => Promise.resolve(Response.json(registry))), actor);
  await screen.findByRole("heading", {name: "Account preview"});
  expect(screen.queryByRole("form", {name: "Request delivery photo restore recovery"})).not.toBeInTheDocument();
});

it("keeps photo recovery read authority separate from publishing and India only", () => {
  const reader = {...publisher, permissions: [{section: "PROGRAM_SETUP", action: "READ", allowed: true}]};
  expect(canReadPhotoRecovery(reader)).toBe(true);
  expect(canManageErasure(reader, boundPhotoRecoveryAction)).toBe(false);
  expect(canReadPhotoRecovery({...reader, selected_country: "NG"})).toBe(false);
  expect(canManageErasure({...publisher, selected_country: "NG"}, boundPhotoRecoveryAction)).toBe(false);
});

it("rejects unsafe photo incident numbers and foreign jurisdictions before submission", () => {
  const payload = {jurisdiction: "IN", expected_revision: 2, evidence_id: notificationPolicy.evidence_id,
    namespace_id: "a0000000-0000-4000-8000-000000000003", descriptor_sha256: "a".repeat(64),
    restore_id: "b0000000-0000-4000-8000-000000000003", source_generation: 19,
    source_checkpoint_sha256: "b".repeat(64), source_inventory_sha256: "c".repeat(64), asset_id: "d0000000-0000-4000-8000-000000000003",
    anchor_sha256: "d".repeat(64), prior_pending_sha256: "e".repeat(64)};
  expect(parseErasurePayload(boundPhotoRecoveryAction, payload)).toEqual(payload);
  for (const field of ["source_generation", "expected_revision"]) {
    for (const value of [0, -1, 1.5, Number.MAX_SAFE_INTEGER + 1, "19"]) {
      expect(parseErasurePayload(boundPhotoRecoveryAction, {...payload, [field]: value})).toBeUndefined();
    }
  }
  expect(parseErasurePayload(boundPhotoRecoveryAction, {...payload, jurisdiction: "NG"})).toBeUndefined();
  expect(parseErasurePayload(boundPhotoRecoveryAction, {...payload, anchor_sha256: "0".repeat(64)})).toBeUndefined();
});

it("reads redacted photo recovery status without caching and rejects completion claims", async () => {
  const fetcher = vi.fn().mockResolvedValueOnce(Response.json({status: "PREPARED"}))
    .mockResolvedValueOnce(Response.json({status: "RUNNING"})).mockResolvedValueOnce(Response.json({status: "BLOCKED"}))
    .mockResolvedValueOnce(Response.json({status: "VERIFIED"})).mockResolvedValueOnce(Response.json({status: "PREPARED", object_key: "private"}));
  vi.stubGlobal("fetch", fetcher);
  const {signal} = new AbortController();
  for (const status of ["PREPARED", "RUNNING", "BLOCKED"]) {
    await expect(getPhotoRecoveryStatus("change-exact", signal)).resolves.toEqual({status});
  }
  await expect(getPhotoRecoveryStatus("change-exact", signal)).rejects.toThrow();
  await expect(getPhotoRecoveryStatus("change-exact", signal)).rejects.toThrow();
  expect(fetcher.mock.calls[0]).toEqual([`${scopePath}/bound-photo-recoveries/change-exact`, expect.objectContaining({signal, cache: "no-store"})]);
});
