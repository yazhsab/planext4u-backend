SET ROLE planext4u_social_owner;

-- Keep comment text owned by the author. Thread references, mentions,
-- engagement and moderation evidence require separate audience decisions.
CREATE FUNCTION social.privacy_export_own_comments(t text,s text,sid text,c char(2),max_rows integer)
RETURNS TABLE(id uuid,country char(2),body text,status text,created_at timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF max_rows IS NULL OR max_rows NOT BETWEEN 1 AND 10001 THEN
  RAISE EXCEPTION 'comment export limit is invalid' USING ERRCODE='23514';
 END IF;
 IF NOT identity.privacy_export_session(t,c,s,sid) THEN RETURN; END IF;
 IF NOT pg_catalog.pg_input_is_valid(t,'uuid') OR NOT pg_catalog.pg_input_is_valid(s,'uuid') THEN RETURN; END IF;
 RETURN QUERY SELECT x.id,x.country,x.body,x.status,x.created_at
 FROM social.comments x
 WHERE x.tenant_id=t::uuid AND x.author_identity_id=s::uuid
 ORDER BY x.country,x.created_at,x.id LIMIT max_rows;
END $$;
REVOKE ALL ON FUNCTION social.privacy_export_own_comments(text,text,text,char,integer) FROM PUBLIC;
GRANT USAGE ON SCHEMA social TO planext4u_identity_runtime;
GRANT EXECUTE ON FUNCTION social.privacy_export_own_comments(text,text,text,char,integer)
 TO planext4u_identity_runtime;
RESET ROLE;
