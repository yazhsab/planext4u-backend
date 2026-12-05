SET ROLE planext4u_social_owner;
ALTER TABLE social.profiles ADD COLUMN revision bigint NOT NULL DEFAULT 1 CHECK(revision>0);
ALTER TABLE social.profiles ALTER COLUMN private SET DEFAULT true;
COMMENT ON COLUMN social.profiles.revision IS 'Owner-authored display/bio/privacy revision; relationship counters remain server-owned.';
RESET ROLE;
