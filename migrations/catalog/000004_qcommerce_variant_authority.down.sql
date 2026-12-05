SET ROLE planext4u_catalog_owner;
DROP TRIGGER qcommerce_publication_mutation ON catalog.items;
DROP FUNCTION catalog.lock_qcommerce_publication_mutation();
DROP VIEW catalog.qcommerce_variant_authority;
RESET ROLE;
