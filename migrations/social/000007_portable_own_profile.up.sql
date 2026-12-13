SET ROLE planext4u_social_owner;

-- The authenticated subject may export only their own profile fields. Avatar
-- assets, relationship edges, other profiles and derived counts stay separate.
CREATE FUNCTION social.privacy_export_own_profile(t text,s text,sid text,c char(2))
RETURNS TABLE(country char(2),handle text,display_name text,bio text,
              private boolean,verified boolean,created_at timestamptz,updated_at timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF NOT identity.privacy_export_session(t,c,s,sid) THEN RETURN; END IF;
 IF NOT pg_catalog.pg_input_is_valid(t,'uuid') OR NOT pg_catalog.pg_input_is_valid(s,'uuid') THEN RETURN; END IF;
 RETURN QUERY SELECT p.country,p.handle,p.display_name,p.bio,p.private,p.verified,p.created_at,p.updated_at
 FROM social.profiles p WHERE p.tenant_id=t::uuid AND p.identity_id=s::uuid LIMIT 1;
END $$;
REVOKE ALL ON FUNCTION social.privacy_export_own_profile(text,text,text,char) FROM PUBLIC;
GRANT USAGE ON SCHEMA social TO planext4u_identity_runtime;
GRANT EXECUTE ON FUNCTION social.privacy_export_own_profile(text,text,text,char)
 TO planext4u_identity_runtime;
RESET ROLE;
