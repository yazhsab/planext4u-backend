SET ROLE planext4u_local_verticals_owner;
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM local_verticals.home_inquiries WHERE revision>1 OR response<>'') OR EXISTS(SELECT 1 FROM local_verticals.home_visits WHERE revision>1) THEN RAISE EXCEPTION 'owner workflow decisions must be preserved before rollback'; END IF;
END $$;
DROP INDEX local_verticals.local_verticals_home_owner_queue_idx;
DROP INDEX local_verticals.local_verticals_classified_owner_queue_idx;
DROP INDEX local_verticals.local_verticals_inquiry_buyer_queue_idx;
DROP INDEX local_verticals.local_verticals_visit_buyer_queue_idx;
DROP INDEX local_verticals.local_verticals_inquiry_listing_idx;
DROP INDEX local_verticals.local_verticals_visit_listing_idx;
ALTER TABLE local_verticals.home_inquiries DROP COLUMN revision,DROP COLUMN updated_at,DROP COLUMN response;
ALTER TABLE local_verticals.home_visits DROP COLUMN revision,DROP COLUMN updated_at;
RESET ROLE;
