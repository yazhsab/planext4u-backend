SET ROLE planext4u_local_verticals_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM local_verticals.plan_purchase_sessions) THEN RAISE EXCEPTION 'listing plan purchase evidence must be archived before rollback'; END IF;END $$;
ALTER TABLE local_verticals.home_listings DROP COLUMN plan_session_id;
ALTER TABLE local_verticals.classified_listings DROP COLUMN plan_session_id;
DROP TABLE local_verticals.plan_purchase_sessions;
RESET ROLE;
