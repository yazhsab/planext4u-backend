import {z} from "zod";
import {requestJSON, type AdminSession} from "./client";

export const subjectPattern = /^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$/;
const accountUUID = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/;
const nilUUID = "00000000-0000-0000-0000-000000000000";
const canonicalUUID = z.string().regex(accountUUID).refine(value => value !== nilUUID);
const jurisdiction = z.enum(["IN", "NG", "GLOBAL"]);
const country = z.enum(["IN", "NG"]);
const timestamp = z.iso.datetime({offset: true});
const digest = z.string().regex(/^[a-f0-9]{64}$/);
const count = z.number().int().min(0).max(1000);
const sample = z.number().int().min(0).max(8);
const versionSample = z.number().int().min(0).max(2);
const versionStorage = z.object({
  sampled_rows: versionSample, with_data: versionSample, markers_only: versionSample, observed_empty: versionSample,
  truncated: versionSample, unversioned: versionSample, unverified: versionSample,
}).refine(value => value.sampled_rows === value.with_data + value.markers_only + value.observed_empty +
  value.truncated + value.unversioned + value.unverified);
const versionNamespace = z.strictObject({
  sampled_rows: versionSample, complete: versionSample, truncated: versionSample, unversioned: versionSample,
  unavailable: versionSample, original_data: versionSample, recorded_derivative_data: versionSample,
  additional_derivative_data: versionSample, delete_markers: versionSample, unexpected_paths: versionSample,
}).refine(value => value.sampled_rows === value.complete + value.truncated + value.unversioned + value.unavailable &&
  [value.original_data, value.recorded_derivative_data, value.additional_derivative_data, value.delete_markers,
    value.unexpected_paths].every(count => count <= value.complete));
const notificationPreferenceField = "notification.preferences";
const savedAddressField = "transaction.saved_addresses";
const privateMediaField = "media.private_assets";
const retentionDays = z.number().int().min(0).max(36500);
const field = z.object({
  id: z.string().max(128), owner: z.string().max(64),
  physical_scope: z.enum(["TENANT_COUNTRY", "TENANT_ACCOUNT_GLOBAL"]), classification: z.string().max(64),
  required_checks: z.array(z.string().max(64)).max(16), authority_protected: z.boolean(),
});
const policy = z.object({
  catalog_fingerprint: digest, evidence_id: z.uuid(),
  rules: z.array(z.object({
    field_id: z.string().max(128), trigger: z.literal("EFFECTIVE_ACCOUNT_DELETION"),
    decision: z.enum(["REVIEW", "RETAIN", "ERASE"]), retention_days: retentionDays.optional(),
  }).refine(rule => {
    if (rule.decision !== "ERASE" || rule.field_id === notificationPreferenceField) return rule.retention_days === undefined;
    return [savedAddressField, privateMediaField].includes(rule.field_id) && rule.retention_days !== undefined;
  })).max(64),
});
const workspace = z.object({
  jurisdiction, catalog_version: z.number().int().positive(), catalog_fingerprint: digest,
  fields: z.array(field).max(64), revision: z.number().int().nonnegative(), policy_active: z.boolean(),
  evidence_reference_current: z.boolean(), policy: policy.optional(), execution_enabled: z.literal(false),
  notification_preference_erasure_enabled: z.boolean().optional(),
  saved_address_erasure_enabled: z.boolean().optional(),
  private_media_erasure_enabled: z.boolean().optional(),
  ready_identity_document_erasure_enabled: z.boolean().optional(),
  unused_delivery_signature_erasure_enabled: z.boolean().optional(),
  bound_delivery_signature_erasure_enabled: z.boolean().optional(),
  bound_signature_restore_recovery_enabled: z.boolean().optional(),
  bound_photo_restore_recovery_enabled: z.boolean().optional(),
  unused_delivery_photo_tombstone_enabled: z.boolean().optional(),
  bound_delivery_photo_erasure_enabled: z.boolean().optional(),
});
const identityFacts = z.object({
  jurisdiction, observed_at: timestamp,
  deletion_lifecycle: z.object({state: z.enum(["NOT_REQUESTED", "RECOVERY_PERIOD", "EFFECTIVE", "COMPLETED", "CANCELLED"]), effective_at: timestamp.optional()}).optional(),
  fields: z.array(z.object({field_id: z.enum(["identity.profile", "identity.provider_binding", "identity.consents", "identity.session_history"]), present: z.boolean(), blockers: z.array(z.literal("UNREVOKED_UNEXPIRED_SESSIONS")).max(1)})).min(1).max(3),
});
const mediaFacts = z.object({
  jurisdiction: country, observed_at: timestamp,
  inventory: z.object({asset_rows: count, pending_upload: count, pending_scan: count, ready: count, rejected: count, expired: count, tombstoned: count, cleanup_pending: count, resource_bound: count, truncated: z.boolean()}),
  storage: z.object({sampled_rows: sample, present: sample, missing_current: sample, unverified: sample, active_retention: sample, elapsed_retention: sample, retention_unverified: sample, legal_hold_on: sample, legal_hold_off: sample, legal_hold_unverified: sample}),
  version_storage: versionStorage.optional(),
  version_namespace: versionNamespace.optional(),
}).refine(value => (!value.version_storage || value.version_storage.sampled_rows <= value.inventory.asset_rows) &&
  (!value.version_namespace || value.version_namespace.sampled_rows <= value.inventory.asset_rows));
const identityAssessment = z.discriminatedUnion("state", [z.object({state: z.literal("OBSERVED"), facts: identityFacts}), z.object({state: z.enum(["NOT_FOUND", "UNAVAILABLE"])})]);
const mediaAssessment = z.discriminatedUnion("state", [z.object({state: z.literal("OBSERVED"), facts: mediaFacts}), z.object({state: z.literal("UNAVAILABLE")})]);
const preview = workspace.extend({
  checked_at: timestamp, source_facts: z.enum(["NOT_CHECKED", "PARTIAL"]),
  findings: z.array(z.object({field_id: z.string().max(128), decision: z.enum(["REVIEW", "RETAIN", "HELD"]), reason: z.string().max(80)})).max(64),
  identity_source_assessment: identityAssessment.optional(), media_source_assessment: mediaAssessment.optional(),
}).refine(value => (value.identity_source_assessment?.state !== "OBSERVED" || value.identity_source_assessment.facts.jurisdiction === value.jurisdiction) &&
  (!value.media_source_assessment || (value.jurisdiction !== "GLOBAL" && (value.media_source_assessment.state !== "OBSERVED" || value.media_source_assessment.facts.jurisdiction === value.jurisdiction))));

export type ErasureJurisdiction = z.infer<typeof jurisdiction>;
export type ErasureWorkspace = z.infer<typeof workspace>;
export type ErasurePreview = z.infer<typeof preview>;
export type MediaVersionStorage = z.infer<typeof versionStorage>;
export type MediaVersionNamespace = z.infer<typeof versionNamespace>;
const path = "/admin/api/v1/policies/data-erasure";
export const notificationPreferenceErasureAction = "ERASE_NOTIFICATION_PREFERENCES";
export const savedAddressErasureAction = "ERASE_SAVED_ADDRESSES";
export const privateMediaErasureAction = "ERASE_PRIVATE_MEDIA_VERSIONS";
export const readyIdentityDocumentErasureAction = "ERASE_READY_IDENTITY_DOCUMENT_VERSIONS";
export const unusedDeliverySignatureErasureAction = "ERASE_UNUSED_DELIVERY_SIGNATURE_VERSIONS";
export const boundDeliverySignatureErasureAction = "ERASE_BOUND_DELIVERY_SIGNATURE_VERSIONS";
export const boundSignatureRecoveryAction = "RECOVER_BOUND_DELIVERY_SIGNATURE_VERSIONS";
export const boundPhotoRecoveryAction = "RECOVER_BOUND_DELIVERY_PHOTO_VERSIONS";
export const unusedDeliveryPhotoTombstoneAction = "RESERVE_UNUSED_DELIVERY_PHOTO_TOMBSTONE";
export const boundDeliveryPhotoErasureAction = "ERASE_BOUND_DELIVERY_PHOTO_VERSIONS";
export const erasureActions = [notificationPreferenceErasureAction, savedAddressErasureAction, privateMediaErasureAction, readyIdentityDocumentErasureAction, unusedDeliverySignatureErasureAction, boundDeliverySignatureErasureAction, boundSignatureRecoveryAction, unusedDeliveryPhotoTombstoneAction, boundDeliveryPhotoErasureAction, boundPhotoRecoveryAction] as const;
export type ErasureAction = typeof erasureActions[number];
export const erasureLabels: Record<ErasureAction, string> = {
  [notificationPreferenceErasureAction]: "notification preference erasure",
  [savedAddressErasureAction]: "saved address erasure",
  [privateMediaErasureAction]: "private media version erasure",
  [readyIdentityDocumentErasureAction]: "ready identity document version erasure",
  [unusedDeliverySignatureErasureAction]: "unused delivery signature version erasure",
  [boundDeliverySignatureErasureAction]: "storage-bound delivery signature erasure",
  [boundSignatureRecoveryAction]: "delivery signature restore recovery",
  [boundPhotoRecoveryAction]: "delivery photo restore recovery",
  [unusedDeliveryPhotoTombstoneAction]: "unused delivery photo reservation",
  [boundDeliveryPhotoErasureAction]: "delivery photo storage erasure",
};

const mediaErasureJobPaths = {
  [privateMediaErasureAction]: "media-jobs",
  [readyIdentityDocumentErasureAction]: "media-jobs",
  [unusedDeliverySignatureErasureAction]: "unused-signature-jobs",
  [boundDeliverySignatureErasureAction]: "bound-signature-jobs",
  [boundDeliveryPhotoErasureAction]: "bound-photo-jobs",
};
export type MediaErasureAction = keyof typeof mediaErasureJobPaths;

export function isMediaVersionErasure(action?: ErasureAction): action is MediaErasureAction {
  return action !== undefined && Object.hasOwn(mediaErasureJobPaths, action);
}

export function isErasureSubject(action: ErasureAction, subject: string): boolean {
  if (action === savedAddressErasureAction || action === unusedDeliverySignatureErasureAction || action === boundDeliverySignatureErasureAction || action === boundSignatureRecoveryAction || action === boundPhotoRecoveryAction || action === unusedDeliveryPhotoTombstoneAction || action === boundDeliveryPhotoErasureAction) {
    return accountUUID.test(subject) && subject !== nilUUID;
  }
  return subjectPattern.test(subject);
}
export const notificationPreferenceErasurePayload = z.strictObject({
  jurisdiction: z.literal("GLOBAL"), expected_revision: z.number().int().positive(), evidence_id: z.uuid(),
});
const countryErasurePayload = z.strictObject({jurisdiction: country, expected_revision: z.number().int().positive(), evidence_id: z.uuid()});
const boundSignatureErasurePayload = countryErasurePayload.extend({
  evidence_id: canonicalUUID, namespace_id: canonicalUUID, descriptor_sha256: digest,
});
const nonzeroDigest = digest.refine(value => value !== "0".repeat(64));
const boundSignatureRecoveryPayload = boundSignatureErasurePayload.extend({
  descriptor_sha256: nonzeroDigest,
  restore_id: canonicalUUID, source_generation: z.number().int().positive(), source_checkpoint_sha256: nonzeroDigest,
  source_inventory_sha256: nonzeroDigest, asset_id: canonicalUUID, anchor_sha256: nonzeroDigest, prior_pending_sha256: nonzeroDigest,
});
const boundPhotoRecoveryPayload = boundSignatureRecoveryPayload.extend({
  jurisdiction: z.literal("IN"), expected_revision: z.number().int().positive().max(Number.MAX_SAFE_INTEGER),
  source_generation: z.number().int().positive().max(Number.MAX_SAFE_INTEGER),
});
const unusedDeliveryPhotoPayload = z.strictObject({
  jurisdiction: z.literal("IN"), expected_revision: z.number().int().positive().max(Number.MAX_SAFE_INTEGER), evidence_id: canonicalUUID,
  task_id: canonicalUUID, order_id: canonicalUUID, customer_id: canonicalUUID, used_photo_id: canonicalUUID,
  asset_id: canonicalUUID, expected_asset_revision: z.literal(3),
}).refine(value => value.used_photo_id !== value.asset_id);
const boundDeliveryPhotoPayload = z.strictObject({
  jurisdiction: z.literal("IN"), expected_revision: z.number().int().positive().max(Number.MAX_SAFE_INTEGER), evidence_id: canonicalUUID,
  namespace_id: canonicalUUID, descriptor_sha256: nonzeroDigest,
  reservation_change_id: z.string().regex(/^change-[a-f0-9]{64}$/),
  task_id: canonicalUUID, order_id: canonicalUUID, customer_id: canonicalUUID, used_photo_id: canonicalUUID,
  asset_id: canonicalUUID, expected_asset_revision: z.literal(4),
}).refine(value => value.used_photo_id !== value.asset_id);
export const deliveryPhotoFields = [
  ["task_id", "Completed delivery task ID"],
  ["order_id", "Completed product order ID"],
  ["customer_id", "Order customer ID"],
  ["used_photo_id", "Retained delivery photo ID"],
  ["asset_id", "Unused delivery photo ID"],
] as const;
export const signatureRecoveryFields = [
  ["restore_id", "Restore incident ID", 36],
  ["source_generation", "Source checkpoint generation", 16],
  ["source_checkpoint_sha256", "Source checkpoint SHA-256", 64],
  ["source_inventory_sha256", "Source inventory SHA-256", 64],
  ["asset_id", "Exact signature asset ID", 36],
  ["anchor_sha256", "Asset anchor SHA-256", 64],
  ["prior_pending_sha256", "Prior pending receipt SHA-256", 64],
] as const;
export const photoRecoveryFields = signatureRecoveryFields.map(([key, label, maxLength]) =>
  [key, key === "asset_id" ? "Exact photo asset ID" : label, maxLength] as const);
type ErasurePolicyTerms = z.infer<typeof notificationPreferenceErasurePayload> | z.infer<typeof countryErasurePayload>;
export type ErasurePayload = ErasurePolicyTerms | z.infer<typeof boundSignatureErasurePayload> | z.infer<typeof boundSignatureRecoveryPayload> | z.infer<typeof unusedDeliveryPhotoPayload> | z.infer<typeof boundDeliveryPhotoPayload>;
export type ErasureTerms = {payload: ErasurePolicyTerms; retentionDays?: number};

export function canManageErasure(session: AdminSession, action: ErasureAction): boolean {
  const global = action === notificationPreferenceErasureAction;
  return session.assurance.fresh_auth && session.assurance.mfa_satisfied &&
    (![unusedDeliveryPhotoTombstoneAction, boundDeliveryPhotoErasureAction, boundPhotoRecoveryAction].includes(action) || session.selected_country === "IN") &&
    ["IN", "NG"].includes(session.selected_country) &&
    (!global || session.selected_country === "IN" && session.allowed_countries.includes("IN") && session.capabilities.includes("admin.country.global")) &&
    ["admin.operations.read", "admin.policy.manage"].every(capability => session.capabilities.includes(capability)) &&
    session.permissions?.some(permission => permission.section === "PROGRAM_SETUP" && permission.action === "PUBLISH" && permission.allowed) === true;
}

export function canReadPhotoRecovery(session: AdminSession): boolean {
  return session.selected_country === "IN" && session.assurance.fresh_auth && session.assurance.mfa_satisfied &&
    ["admin.operations.read", "admin.policy.manage"].every(capability => session.capabilities.includes(capability)) &&
    session.permissions?.some(permission => permission.section === "PROGRAM_SETUP" && permission.action === "READ" && permission.allowed) === true;
}

export function parseErasurePayload(action: ErasureAction, payload: unknown): ErasurePayload | undefined {
  if (action === boundPhotoRecoveryAction) return boundPhotoRecoveryPayload.safeParse(payload).data;
  if (action === boundDeliveryPhotoErasureAction) return parseBoundDeliveryPhotoPayload(payload);
  if (action === unusedDeliveryPhotoTombstoneAction) return parseUnusedDeliveryPhotoPayload(payload);
  if (action === boundDeliverySignatureErasureAction) return boundSignatureErasurePayload.safeParse(payload).data;
  if (action === boundSignatureRecoveryAction) return parseSignatureRecoveryPayload(payload);
  return (action === notificationPreferenceErasureAction ? notificationPreferenceErasurePayload : countryErasurePayload).safeParse(payload).data;
}

export function parseBoundDeliveryPhotoPayload(payload: unknown) { return boundDeliveryPhotoPayload.safeParse(payload).data; }

export function parseUnusedDeliveryPhotoPayload(payload: unknown) {
  return unusedDeliveryPhotoPayload.safeParse(payload).data;
}

export function parseSignatureRecoveryPayload(payload: unknown) {
  return boundSignatureRecoveryPayload.safeParse(payload).data;
}

export function erasureTerms(workspace: ErasureWorkspace, action: ErasureAction): ErasureTerms | undefined {
  const current = workspace.policy;
  const global = action === notificationPreferenceErasureAction;
  const [enabled, fieldID, owner] = global ? [workspace.notification_preference_erasure_enabled, notificationPreferenceField, "notification"] :
    action === savedAddressErasureAction ? [workspace.saved_address_erasure_enabled, savedAddressField, "transaction"] :
      [workspace.private_media_erasure_enabled &&
        (action !== readyIdentityDocumentErasureAction || workspace.ready_identity_document_erasure_enabled) &&
        (action !== unusedDeliverySignatureErasureAction || workspace.unused_delivery_signature_erasure_enabled) &&
        (action !== boundDeliverySignatureErasureAction || workspace.bound_delivery_signature_erasure_enabled) &&
        (action !== unusedDeliveryPhotoTombstoneAction || workspace.jurisdiction === "IN" && workspace.unused_delivery_photo_tombstone_enabled) &&
        (action !== boundDeliveryPhotoErasureAction || workspace.jurisdiction === "IN" && workspace.bound_delivery_photo_erasure_enabled) &&
        (action !== boundPhotoRecoveryAction || workspace.jurisdiction === "IN" && workspace.bound_photo_restore_recovery_enabled) &&
        (action !== boundSignatureRecoveryAction || workspace.bound_signature_restore_recovery_enabled), privateMediaField, "media"];
  if (!enabled || global !== (workspace.jurisdiction === "GLOBAL") || !workspace.policy_active || !workspace.evidence_reference_current ||
    current?.catalog_fingerprint !== workspace.catalog_fingerprint) return;
  if (!workspace.fields.some(field => field.id === fieldID && field.owner === owner &&
    field.physical_scope === (global ? "TENANT_ACCOUNT_GLOBAL" : "TENANT_COUNTRY") && !field.authority_protected)) return;
  const rules = current.rules.filter(rule => rule.field_id === fieldID);
  if (rules.length !== 1 || rules[0]?.decision !== "ERASE") return;
  const payload = (global ? notificationPreferenceErasurePayload : countryErasurePayload).safeParse({
    jurisdiction: workspace.jurisdiction, expected_revision: workspace.revision, evidence_id: current.evidence_id,
  }).data;
  if (payload) return {payload, retentionDays: rules[0].retention_days};
}

const mediaJobStatus = z.object({status: z.enum(["QUEUED", "RUNNING", "RETRY", "BLOCKED", "VERIFIED"])});
const addressReceiptStatus = z.object({status: z.enum(["ERASED", "ERASED_RETAINING_HISTORY"])});
const signatureRecoveryStatus = z.strictObject({status: z.literal("PREPARED")});
const photoRecoveryStatus = z.strictObject({status: z.enum(["PREPARED", "RUNNING", "BLOCKED"])});
const photoTombstoneStatus = z.strictObject({status: z.literal("PROVIDER_PROOF_REQUIRED")});

export function getDeliveryPhotoTombstoneStatus(changeID: string, signal: AbortSignal) {
  return requestJSON(`${path}/unused-photo-tombstones/${encodeURIComponent(changeID)}`, photoTombstoneStatus, {signal, cache: "no-store"});
}

export function getMediaErasureStatus(changeID: string, signal: AbortSignal, action: MediaErasureAction) {
  return requestJSON(`${path}/${mediaErasureJobPaths[action]}/${encodeURIComponent(changeID)}`, mediaJobStatus, {signal, cache: "no-store"});
}

export function getAddressErasureStatus(changeID: string, signal: AbortSignal) {
  return requestJSON(`${path}/address-receipts/${encodeURIComponent(changeID)}`, addressReceiptStatus, {signal, cache: "no-store"});
}

export function getSignatureRecoveryStatus(changeID: string, signal: AbortSignal) {
  return requestJSON(`${path}/bound-signature-recoveries/${encodeURIComponent(changeID)}`, signatureRecoveryStatus, {signal, cache: "no-store"});
}

export function getPhotoRecoveryStatus(changeID: string, signal: AbortSignal) {
  return requestJSON(`${path}/bound-photo-recoveries/${encodeURIComponent(changeID)}`, photoRecoveryStatus, {signal, cache: "no-store"});
}

export async function getErasureWorkspace(scope: ErasureJurisdiction, signal: AbortSignal) {
  const query = new URLSearchParams({jurisdiction: scope});
  const data = await requestJSON(`${path}?${query.toString()}`, workspace, {signal, cache: "no-store"});
  if (data.jurisdiction !== scope) throw new Error("The registry returned a different jurisdiction.");
  return data;
}

export async function previewErasure(scope: ErasureJurisdiction, subject: string, csrf: string, signal: AbortSignal) {
  const data = await requestJSON(`${path}/preview`, preview, {
    method: "POST", signal, cache: "no-store",
    headers: {"X-CSRF-Token": csrf, "Content-Type": "application/json"},
    body: JSON.stringify({jurisdiction: scope, subject_id: subject}),
  });
  if (data.jurisdiction !== scope) throw new Error("The preview returned a different jurisdiction.");
  return data;
}
