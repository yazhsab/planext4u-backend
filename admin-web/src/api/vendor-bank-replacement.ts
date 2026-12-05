import {z} from "zod";

import {requestJSON, type AdminOperationChange, type AdminSession} from "./client";

export const vendorBankReplacementAction = "REPLACE_VENDOR_BANK_DESTINATION";
export const vendorBankProposalID = z.string().regex(/^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/)
  .refine(value => value !== "00000000-0000-0000-0000-000000000000");
const revision = z.number().int().positive();
const lastFour = z.string().regex(/^[0-9]{4}$/);
const timestamp = z.iso.datetime({offset: true});

const proposalSchema = z.object({
  id: vendorBankProposalID,
  vendor_id: vendorBankProposalID,
  expected_application_revision: revision,
  current_application_revision: revision,
  applied_application_revision: revision.optional(),
  status: z.enum(["PENDING_APPROVAL", "CANCELLED", "APPLIED"]),
  candidate_last4: lastFour,
  current_last4: lastFour.optional(),
  created_at: timestamp,
  updated_at: timestamp,
});
const queueLimit = 20;
const queuePath = "/admin/api/v1/vendor-bank-replacement-requests";
const queueSchema = z.object({
  items: z.array(proposalSchema).max(queueLimit), next_cursor: vendorBankProposalID.optional(),
}).refine(page => page.items.every(item => item.status === "PENDING_APPROVAL") &&
  new Set(page.items.map(item => item.id)).size === page.items.length && (!page.next_cursor || page.items.length > 0));

export const vendorBankReplacementPayload = z.strictObject({
  expected_application_revision: revision,
  proposal_id: vendorBankProposalID,
});

export type VendorBankProposal = z.infer<typeof proposalSchema>;
export type VendorBankReplacementTerms = z.infer<typeof vendorBankReplacementPayload>;

export function canReadVendorBankReplacement(session: AdminSession): boolean {
  return session.selected_country === "IN" && session.allowed_countries.includes("IN") &&
    session.assurance.mfa_satisfied && session.capabilities.includes("admin.policy.manage") &&
    hasHubPermissions(session, "READ");
}

export function canPublishVendorBankReplacement(session: AdminSession): boolean {
  return canReadVendorBankReplacement(session) && session.capabilities.includes("admin.operations.read") && hasHubPermissions(session, "PUBLISH");
}

function hasHubPermissions(session: AdminSession, action: "READ" | "PUBLISH"): boolean {
  return ["PARTNER_HUB", "INTEGRATION_HUB"].every(section => session.permissions?.some(permission =>
    permission.section === section && permission.action === action && permission.allowed));
}

export function isVendorBankReplacement(change: AdminOperationChange): boolean {
  return change.command.domain === "POLICY" && change.command.action === vendorBankReplacementAction;
}

export function isCurrentVendorBankProposal(proposal: VendorBankProposal): boolean {
  return proposal.status === "PENDING_APPROVAL" && proposal.current_application_revision === proposal.expected_application_revision;
}

export async function getVendorBankProposal(proposalID: string, signal: AbortSignal): Promise<VendorBankProposal> {
  const proposal = await requestJSON(`${queuePath}/${encodeURIComponent(proposalID)}`, proposalSchema, {signal, cache: "no-store"});
  if (proposal.id !== proposalID) throw new Error("The service returned a different proposal.");
  return proposal;
}

export async function listVendorBankProposals(cursor: string, signal: AbortSignal) {
  const query = new URLSearchParams({limit: String(queueLimit)});
  if (cursor) query.set("cursor", cursor);
  const page = await requestJSON(`${queuePath}?${query.toString()}`, queueSchema, {signal, cache: "no-store"});
  if (cursor && page.next_cursor === cursor) throw new Error("The proposal queue returned a repeated cursor.");
  return page;
}
