SET ROLE planext4u_configuration_owner;
GRANT USAGE ON SCHEMA configuration TO planext4u_local_verticals_runtime;
GRANT SELECT ON configuration.geography_nodes,configuration.geography_postal_codes,configuration.vendor_geographic_reach,configuration.delivery_geographic_locations,configuration.classified_city_geography TO planext4u_local_verticals_runtime;
CREATE FUNCTION configuration.classified_coordinate(value jsonb) RETURNS bigint LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT CASE WHEN jsonb_typeof(value)='number' AND value::text ~ '^-?[0-9]{1,9}$' THEN(value::text)::bigint ELSE NULL END
$$;
REVOKE ALL ON FUNCTION configuration.classified_coordinate(jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.classified_coordinate(jsonb) TO planext4u_local_verticals_runtime;
CREATE FUNCTION configuration.classified_distance_meters(latitude bigint,longitude bigint,target_latitude bigint,target_longitude bigint) RETURNS double precision LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 WITH value AS(SELECT LEAST(1::double precision,GREATEST(0::double precision,power(sin(radians((target_latitude-latitude)::double precision/1000000)/2),2)+cos(radians(latitude::double precision/1000000))*cos(radians(target_latitude::double precision/1000000))*power(sin(radians((target_longitude-longitude)::double precision/1000000)/2),2))) h)
 SELECT 12742017.6*atan2(sqrt(h),sqrt(GREATEST(0::double precision,1-h))) FROM value
$$;
REVOKE ALL ON FUNCTION configuration.classified_distance_meters(bigint,bigint,bigint,bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.classified_distance_meters(bigint,bigint,bigint,bigint) TO planext4u_local_verticals_runtime;
RESET ROLE;
