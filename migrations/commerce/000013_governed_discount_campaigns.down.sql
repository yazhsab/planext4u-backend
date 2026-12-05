SET ROLE planext4u_commerce_owner;
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM commerce.promotion_campaign_commands) OR EXISTS(SELECT 1 FROM commerce.promotion_campaign_versions) THEN
  RAISE EXCEPTION 'governed promotion history requires a compatible forward reader; archival rollback is refused';
 END IF;
END $$;
DROP TRIGGER promotion_checkout_authorization ON commerce.checkout_place_intents;
DROP FUNCTION commerce.guard_promotion_checkout_authorization();
DROP VIEW commerce.promotion_publication_scopes;
DROP VIEW commerce.promotion_discount_authority;
DROP TABLE commerce.promotion_campaign_commands;
ALTER TABLE commerce.promotion_campaign_heads DROP CONSTRAINT promotion_active_version_fk;
DROP TABLE commerce.promotion_campaign_versions;
DROP TABLE commerce.promotion_campaign_heads;
DROP FUNCTION commerce.promotion_authority_immutable();
DROP FUNCTION commerce.promotion_authority_scope_lock();
RESET ROLE;
