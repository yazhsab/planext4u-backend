SET ROLE planext4u_local_verticals_owner;
CREATE FUNCTION local_verticals.home_public_latitude(latitude double precision) RETURNS double precision LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$ SELECT CASE WHEN floor((latitude+90)*20)<=0 THEN -90::double precision WHEN floor((latitude+90)*20)>=3599 THEN 90::double precision ELSE (floor((latitude+90)*20)+0.5)/20-90 END $$;
CREATE FUNCTION local_verticals.home_public_longitude(latitude double precision,longitude double precision) RETURNS double precision LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 WITH grid AS(SELECT 360/GREATEST(1::double precision,floor(7200*cos(radians(LEAST(90::double precision,abs(local_verticals.home_public_latitude(latitude))+0.025))))) AS width)
 SELECT (floor(((CASE WHEN longitude=180 THEN -180 ELSE longitude END)+180)/width)+0.5)*width-180 FROM grid
$$;
CREATE FUNCTION local_verticals.home_public_distance_km(latitude double precision,longitude double precision,center_latitude double precision,center_longitude double precision) RETURNS double precision LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT 12742*asin(sqrt(LEAST(1::double precision,GREATEST(0::double precision,power(sin(radians(local_verticals.home_public_latitude(latitude)-center_latitude)/2),2)+cos(radians(local_verticals.home_public_latitude(latitude)))*cos(radians(center_latitude))*power(sin(radians(local_verticals.home_public_longitude(latitude,longitude)-center_longitude)/2),2)))))
$$;
CREATE INDEX local_verticals_home_coarse_geo_idx ON local_verticals.home_listings(tenant_id,country,local_verticals.home_public_latitude(latitude),local_verticals.home_public_longitude(latitude,longitude)) WHERE status='ACTIVE';
GRANT EXECUTE ON FUNCTION local_verticals.home_public_latitude(double precision),local_verticals.home_public_longitude(double precision,double precision),local_verticals.home_public_distance_km(double precision,double precision,double precision,double precision) TO planext4u_local_verticals_runtime;
RESET ROLE;
