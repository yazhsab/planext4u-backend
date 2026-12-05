import {z} from "zod";
import {APIError, requestJSON, type AdminOperationChange, type AdminSession} from "./client";

export const vendorBoostRateAction = "PUBLISH_VENDOR_BOOST_RATE";
const currencySchema = z.enum(["INR", "NGN"]);
export const boostPlacement = z.string().regex(/^[A-Z][A-Z0-9_]{0,63}$/);
export const boostDuration = z.number().int().min(1).max(2_147_483_647);
const revision = z.number().int().min(1).max(Number.MAX_SAFE_INTEGER);
const rateID = z.string().regex(/^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/).refine(value => value !== "00000000-0000-0000-0000-000000000000");
const price = z.number().int().positive().max(Number.MAX_SAFE_INTEGER);
const exactInstant = z.iso.datetime({offset: true}).refine(value => !/\.\d{7,}/.test(value));
const core = {
  currency: currencySchema,
  effective_at: exactInstant,
  evidence_sha256: z.string().regex(/^[a-f0-9]{64}$/).refine(value => value !== "0".repeat(64)),
};
const available = {state: z.literal("AVAILABLE"), price_minor: price, expires_at: exactInstant};
const paused = {state: z.literal("PAUSED")};
const headFields = {...core, id: rateID, revision};
const publicationFields = {
  ...core,
  placement_code: boostPlacement,
  duration_seconds: boostDuration,
  expected_revision: z.number().int().min(0).max(Number.MAX_SAFE_INTEGER - 1),
};

export const vendorBoostRateTerms = z.discriminatedUnion("state", [
  z.strictObject({...publicationFields, ...available}),
  z.strictObject({...publicationFields, ...paused}),
]).refine(value => value.state === "PAUSED" || laterBoostInstant(value.expires_at, value.effective_at));

const rateHead = z.discriminatedUnion("state", [
  z.strictObject({...headFields, ...available}),
  z.strictObject({...headFields, ...paused}),
]).refine(value => value.state === "PAUSED" || laterBoostInstant(value.expires_at, value.effective_at));

const workspace = z.strictObject({
  enabled: z.boolean(),
  country: z.string().regex(/^[A-Z]{2}$/),
  placement_code: boostPlacement.optional(),
  duration_seconds: boostDuration.optional(),
  head: rateHead.nullable(),
});

export type VendorBoostRateTerms = z.infer<typeof vendorBoostRateTerms>;
export type VendorBoostRateHead = z.infer<typeof rateHead>;
export type VendorBoostRateScope = {placement_code: string; duration_seconds: number};

export function laterBoostInstant(left: string, right: string) {
  const micros = (value: string) => {
    const millis = Date.parse(value);
    if (!Number.isFinite(millis)) return undefined;
    const fraction = /\.(\d{1,6})/.exec(value)?.[1] ?? "";
    return BigInt(millis) * 1_000n + BigInt(fraction.padEnd(6, "0").slice(3));
  };
  const a = micros(left), b = micros(right);
  return a !== undefined && b !== undefined && a > b;
}

export function boostRateCurrency(country: string) {
  return country === "IN" ? "INR" : country === "NG" ? "NGN" : undefined;
}

export function canReadVendorBoostRates(session: AdminSession) {
  return Boolean(boostRateCurrency(session.selected_country)) &&
    session.capabilities.includes("admin.campaign.manage") &&
    session.permissions?.some(value => value.section === "COMMUNICATIONS" && value.action === "READ" && value.allowed) === true;
}

export function canPublishVendorBoostRates(session: AdminSession) {
  return canReadVendorBoostRates(session) && session.capabilities.includes("admin.operations.read") &&
    session.permissions?.some(value => value.section === "COMMUNICATIONS" && value.action === "PUBLISH" && value.allowed) === true;
}

export function isVendorBoostRateChange(change: AdminOperationChange) {
  return change.command.domain === "CAMPAIGN" && change.command.action === vendorBoostRateAction;
}

export function parseVendorBoostRateChange(change: AdminOperationChange) {
  if (!isVendorBoostRateChange(change) || !rateID.safeParse(change.command.target_id).success) return undefined;
  const terms = vendorBoostRateTerms.safeParse(change.command.payload).data;
  return terms?.currency === boostRateCurrency(change.country) ? terms : undefined;
}

export function vendorBoostRateQueryKey(session: AdminSession, scope?: VendorBoostRateScope) {
  return ["admin", "vendor-boost-rates", session.subject_id, session.selected_country,
    session.assurance.auth_time, session.policy_revision, session.global_policy_revision, scope] as const;
}

export async function getVendorBoostRates(country: string, scope?: VendorBoostRateScope, signal?: AbortSignal) {
  const query = scope ? new URLSearchParams({
    placement_code: scope.placement_code, duration_seconds: String(scope.duration_seconds),
  }).toString() : "";
  const value = await requestJSON(`/admin/api/v1/promotions/vendor-boost-rates${query ? `?${query}` : ""}`,
    workspace, {signal, cache: "no-store"});
  if (value.country !== country || value.placement_code !== scope?.placement_code ||
      value.duration_seconds !== scope?.duration_seconds ||
      value.head && (!scope || !value.enabled || value.head.currency !== boostRateCurrency(country))) {
    throw new APIError(502, "VENDOR_BOOST_RATE_SCOPE_INVALID", "The rate response could not be verified for this selected scope.");
  }
  return value;
}
