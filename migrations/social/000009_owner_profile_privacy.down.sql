SET ROLE planext4u_social_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM social.profiles WHERE revision>1) THEN RAISE EXCEPTION 'owner privacy/profile decisions must be preserved before rollback'; END IF;END $$;
ALTER TABLE social.profiles ALTER COLUMN private SET DEFAULT false;
ALTER TABLE social.profiles DROP COLUMN revision;
RESET ROLE;
