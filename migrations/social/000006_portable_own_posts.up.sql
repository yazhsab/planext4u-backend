SET ROLE planext4u_social_owner;

-- Export only authored content. Media objects, moderation evidence, private
-- messages, other participants and reward metadata require separate owners.
CREATE FUNCTION social.privacy_export_own_posts(t text,s text,sid text,c char(2),max_rows integer)
RETURNS TABLE(id uuid,country char(2),revision bigint,body text,hashtags text[],
              status text,created_at timestamptz,updated_at timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF max_rows IS NULL OR max_rows NOT BETWEEN 1 AND 10001 THEN
  RAISE EXCEPTION 'post export limit is invalid' USING ERRCODE='23514';
 END IF;
 IF NOT identity.privacy_export_session(t,c,s,sid) THEN RETURN; END IF;
 IF NOT pg_catalog.pg_input_is_valid(t,'uuid') OR NOT pg_catalog.pg_input_is_valid(s,'uuid') THEN RETURN; END IF;
 RETURN QUERY SELECT p.id,p.country,p.revision,p.body,p.hashtags,p.status,p.created_at,p.updated_at
 FROM social.posts p
 WHERE p.tenant_id=t::uuid AND p.author_identity_id=s::uuid
 ORDER BY p.country,p.created_at,p.id LIMIT max_rows;
END $$;
REVOKE ALL ON FUNCTION social.privacy_export_own_posts(text,text,text,char,integer) FROM PUBLIC;
GRANT USAGE ON SCHEMA social TO planext4u_identity_runtime;
GRANT EXECUTE ON FUNCTION social.privacy_export_own_posts(text,text,text,char,integer)
 TO planext4u_identity_runtime;
RESET ROLE;
