SET ROLE planext4u_supply_owner;

ALTER TABLE supply.promotions
  ADD COLUMN revision bigint NOT NULL DEFAULT 1,
  ADD COLUMN submitted_at timestamptz,
  ADD COLUMN reviewed_at timestamptz,
  ADD COLUMN review_reason_code text,
  ADD CONSTRAINT promotion_review_state CHECK (
    (revision=1 AND status NOT IN ('PENDING_REVIEW','REVIEW_APPROVED','REVIEW_REJECTED')
      AND submitted_at IS NULL AND reviewed_at IS NULL AND review_reason_code IS NULL)
    OR (revision=2 AND status='PENDING_REVIEW' AND submitted_at IS NOT NULL
      AND reviewed_at IS NULL AND review_reason_code IS NULL)
    OR (revision=3 AND submitted_at IS NOT NULL AND reviewed_at IS NOT NULL
      AND reviewed_at>=submitted_at AND review_reason_code IS NOT NULL
      AND (
        (status='REVIEW_APPROVED' AND review_reason_code='PLANNING_APPROVED')
        OR (status='REVIEW_REJECTED' AND review_reason_code IN ('NEEDS_CHANGES','POLICY_CONCERN','INELIGIBLE_TERMS'))
      ))
  );

CREATE INDEX promotion_vendor_list ON supply.promotions(tenant_id,country,vendor_identity_id,id);
CREATE INDEX promotion_pending_review ON supply.promotions(tenant_id,country,id) WHERE status='PENDING_REVIEW';

CREATE FUNCTION supply.guard_promotion_review_transition() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
  IF OLD.status='DRAFT' AND OLD.revision=1 AND NEW.status='PENDING_REVIEW' AND NEW.revision=2 THEN
    RETURN NEW;
  END IF;
  IF OLD.status='PENDING_REVIEW' AND OLD.revision=2
    AND NEW.status IN ('REVIEW_APPROVED','REVIEW_REJECTED') AND NEW.revision=3
    AND NEW.submitted_at=OLD.submitted_at THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'invalid vendor promotion review transition' USING ERRCODE='23514';
END;
$$;
CREATE TRIGGER guard_promotion_review_transition BEFORE UPDATE ON supply.promotions
  FOR EACH ROW EXECUTE FUNCTION supply.guard_promotion_review_transition();

CREATE FUNCTION supply.lock_approved_promotion_vendor(tenant uuid, region text, vendor uuid)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
  SELECT COALESCE((
    SELECT a.verified AND a.status='APPROVED'
    FROM supply.vendor_applications a
    WHERE a.tenant_id=tenant AND a.country=region AND a.vendor_identity_id=vendor
    FOR SHARE
  ),false)
$$;
REVOKE ALL ON FUNCTION supply.lock_approved_promotion_vendor(uuid,text,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION supply.lock_approved_promotion_vendor(uuid,text,uuid) TO planext4u_supply_runtime,planext4u_admin_runtime;

REVOKE INSERT, UPDATE, DELETE ON supply.promotions FROM planext4u_supply_runtime;
GRANT INSERT (id,tenant_id,country,vendor_identity_id,title,kind,budget_minor,currency,status,starts_at,ends_at,impressions,conversions)
  ON supply.promotions TO planext4u_supply_runtime;
GRANT UPDATE (status,revision,submitted_at) ON supply.promotions TO planext4u_supply_runtime;
GRANT USAGE ON SCHEMA supply TO planext4u_admin_runtime;
GRANT SELECT ON supply.promotions TO planext4u_admin_runtime;
GRANT UPDATE (status,revision,reviewed_at,review_reason_code) ON supply.promotions TO planext4u_admin_runtime;

COMMENT ON COLUMN supply.promotions.reviewed_at IS 'Independently governed planning review. No placement, charge or spending authority.';
RESET ROLE;
