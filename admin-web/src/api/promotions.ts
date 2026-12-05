import {z} from "zod";
import {requestJSON} from "./client";

const whole = z.number().int().nonnegative().max(Number.MAX_SAFE_INTEGER);
const fingerprint = z.string().regex(/^[a-f0-9]{64}$/);
const terms = z.object({
  code:z.string().regex(/^[A-Z0-9][A-Z0-9_-]{2,31}$/),
  title:z.string().min(2).max(160),
  currency:z.enum(["INR", "NGN"]),
  minimum_subtotal_minor:whole,
  discount_basis_points:whole.max(10_000),
  maximum_discount_minor:whole,
  starts_at:z.iso.datetime({offset:true}),
  ends_at:z.iso.datetime({offset:true}),
}).refine(value=>Date.parse(value.ends_at)>Date.parse(value.starts_at), "Campaign end must follow its start");
const authority = z.object({campaign_id:z.uuid(), revision:whole.positive(), draft_revision:whole.positive(), fingerprint, terms});
const campaign = z.object({
  id:z.uuid(), revision:whole.positive(), draft_revision:whole.positive(),
  draft_fingerprint:fingerprint, draft:terms, published:authority.optional(),
  updated_at:z.iso.datetime({offset:true}),
}).refine(value=>value.draft_revision<=value.revision&&(!value.published||(value.published.campaign_id===value.id&&value.published.revision<=value.revision&&value.published.draft_revision<=value.draft_revision)), "Campaign authority does not match its revision");
const workspace = z.object({enabled:z.boolean(), items:z.array(campaign).max(100), next_cursor:z.uuid().optional()});
const vendorPromotionReview = z.object({
  id: z.uuid(),
  vendor_id: z.uuid(),
  title: z.string(),
  kind: z.string(),
  budget: z.object({
    amount_minor: z.number().nonnegative(),
    currency: z.string().regex(/^[A-Z]{3}$/),
  }),
  status: z.literal("PENDING_REVIEW"),
  revision: z.literal(2),
  starts_at: z.iso.datetime({offset: true}),
  ends_at: z.iso.datetime({offset: true}),
  submitted_at: z.iso.datetime({offset: true}),
});
const vendorPromotionReviewPage = z.object({
  items: z.array(vendorPromotionReview).max(100),
  next_cursor: z.uuid().optional(),
});

export type PromotionTerms = z.infer<typeof terms>;
export type PromotionCampaign = z.infer<typeof campaign>;
export type PromotionWorkspace = z.infer<typeof workspace>;

export function getPromotions(after = "", signal?:AbortSignal):Promise<PromotionWorkspace> {
  const query = new URLSearchParams({limit:"50"});
  if (after) query.set("after", after);
  return requestJSON(`/admin/api/v1/promotions?${query.toString()}`, workspace, {signal});
}
export function getPromotion(id:string, signal?:AbortSignal):Promise<PromotionCampaign> {
  return requestJSON(`/admin/api/v1/promotions/${encodeURIComponent(id)}`, campaign, {signal});
}

export function getVendorPromotionReviews(after: string, signal?: AbortSignal) {
  const query = new URLSearchParams({limit: "25"});
  if (after) query.set("after", after);
  return requestJSON(`/admin/api/v1/promotions/vendor-reviews?${query.toString()}`, vendorPromotionReviewPage, {signal});
}
