SET ROLE planext4u_local_verticals_owner;
ALTER TABLE local_verticals.classified_listings DROP CONSTRAINT classified_listings_status_check;
ALTER TABLE local_verticals.classified_listings ADD CONSTRAINT classified_listings_status_check CHECK(status IN('PUBLISHED','PENDING_REVIEW','EXPIRED','REMOVED','WITHDRAWN'));
RESET ROLE;
