SET ROLE planext4u_local_verticals_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM local_verticals.classified_listings WHERE status='WITHDRAWN') THEN RAISE EXCEPTION 'owner withdrawals must be preserved before rollback'; END IF;END $$;
ALTER TABLE local_verticals.classified_listings DROP CONSTRAINT classified_listings_status_check;
ALTER TABLE local_verticals.classified_listings ADD CONSTRAINT classified_listings_status_check CHECK(status IN('PUBLISHED','PENDING_REVIEW','EXPIRED','REMOVED'));
RESET ROLE;
