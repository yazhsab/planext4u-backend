SET ROLE planext4u_commerce_owner;

CREATE FUNCTION commerce.privacy_export_customer_addresses(t text,s text,sid text,c char(2),max_rows integer)
RETURNS TABLE(id uuid,country char(2),label text,line1 text,line2 text,postal_code text,
              locality text,latitude double precision,longitude double precision,
              serviceable boolean,is_default boolean,active boolean,revision bigint,
              geography_area_id text,created_at timestamptz,updated_at timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,commerce AS $$
BEGIN
 IF max_rows IS NULL OR max_rows NOT BETWEEN 1 AND 10001 THEN
  RAISE EXCEPTION 'address export limit is invalid' USING ERRCODE='23514';
 END IF;
 IF NOT identity.privacy_export_session(t,c,s,sid) THEN RETURN; END IF;
 IF NOT pg_catalog.pg_input_is_valid(t,'uuid') OR NOT pg_catalog.pg_input_is_valid(s,'uuid') THEN RETURN; END IF;
 RETURN QUERY SELECT a.id,a.country,a.label,a.line1,a.line2,a.postal_code,
                     a.locality,a.latitude,a.longitude,a.serviceable,a.is_default,
                     a.active,a.revision,a.geography->>'area_id',a.created_at,a.updated_at
 FROM commerce.customer_addresses a
 WHERE a.tenant_id=t::uuid AND a.customer_identity_id=s::uuid
 ORDER BY a.country,a.created_at,a.id LIMIT max_rows;
END $$;
REVOKE ALL ON FUNCTION commerce.privacy_export_customer_addresses(text,text,text,char,integer) FROM PUBLIC;
GRANT USAGE ON SCHEMA commerce TO planext4u_identity_runtime;
GRANT EXECUTE ON FUNCTION commerce.privacy_export_customer_addresses(text,text,text,char,integer)
 TO planext4u_identity_runtime;
RESET ROLE;
