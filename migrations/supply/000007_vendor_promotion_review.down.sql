SET ROLE planext4u_supply_owner;
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM supply.promotions WHERE revision>1) THEN
    RAISE EXCEPTION 'vendor promotion review history requires a forward migration';
  END IF;
END;
$$;
REVOKE SELECT, UPDATE (status,revision,reviewed_at,review_reason_code)
  ON supply.promotions FROM planext4u_admin_runtime;
REVOKE UPDATE (status,revision,submitted_at) ON supply.promotions FROM planext4u_supply_runtime;
REVOKE INSERT (id,tenant_id,country,vendor_identity_id,title,kind,budget_minor,currency,status,starts_at,ends_at,impressions,conversions)
  ON supply.promotions FROM planext4u_supply_runtime;
GRANT INSERT, UPDATE, DELETE ON supply.promotions TO planext4u_supply_runtime;
DROP FUNCTION supply.lock_approved_promotion_vendor(uuid,text,uuid);
DROP TRIGGER guard_promotion_review_transition ON supply.promotions;
DROP FUNCTION supply.guard_promotion_review_transition();
DROP INDEX supply.promotion_pending_review;
DROP INDEX supply.promotion_vendor_list;
ALTER TABLE supply.promotions
  DROP CONSTRAINT promotion_review_state,
  DROP COLUMN review_reason_code,
  DROP COLUMN reviewed_at,
  DROP COLUMN submitted_at,
  DROP COLUMN revision;
RESET ROLE;
