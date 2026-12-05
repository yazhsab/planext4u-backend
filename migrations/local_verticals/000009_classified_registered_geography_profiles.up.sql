SET ROLE planext4u_local_verticals_owner;
ALTER TABLE local_verticals.classified_listings
 ADD COLUMN registered_city_id uuid,
 ADD COLUMN registered_neighborhood_id uuid,
 ADD COLUMN publisher_kind text NOT NULL DEFAULT 'USER' CHECK(publisher_kind IN('USER','VENDOR')),
 ADD COLUMN job_profile jsonb CHECK(job_profile IS NULL OR(category='JOBS' AND jsonb_typeof(job_profile)='object')),
 ADD COLUMN matrimony_profile jsonb CHECK(matrimony_profile IS NULL OR(category='MATRIMONY' AND jsonb_typeof(matrimony_profile)='object')),
 ADD CONSTRAINT classified_neighborhood_requires_city CHECK(registered_neighborhood_id IS NULL OR registered_city_id IS NOT NULL);
CREATE INDEX classified_registered_city ON local_verticals.classified_listings(tenant_id,country,registered_city_id,updated_at,id) WHERE status='PUBLISHED';
CREATE INDEX classified_registered_neighborhood ON local_verticals.classified_listings(tenant_id,country,registered_neighborhood_id,updated_at,id) WHERE status='PUBLISHED';
GRANT UPDATE(registered_city_id,registered_neighborhood_id,job_profile,matrimony_profile,publisher_kind) ON local_verticals.classified_listings TO planext4u_local_verticals_runtime;
RESET ROLE;
