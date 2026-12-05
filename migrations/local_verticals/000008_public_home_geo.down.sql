SET ROLE planext4u_local_verticals_owner;
DROP INDEX local_verticals.local_verticals_home_coarse_geo_idx;
DROP FUNCTION local_verticals.home_public_distance_km(double precision,double precision,double precision,double precision);
DROP FUNCTION local_verticals.home_public_longitude(double precision,double precision);
DROP FUNCTION local_verticals.home_public_latitude(double precision);
RESET ROLE;
