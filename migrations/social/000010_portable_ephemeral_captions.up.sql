SET ROLE planext4u_social_owner;

-- Story/reel captions are authored data. Media jobs and assets, viewers,
-- moderation and delivery metadata stay outside this portable section.
CREATE FUNCTION social.privacy_export_own_ephemeral_captions(t text,s text,sid text,c char(2),max_rows integer)
RETURNS TABLE(id uuid,country char(2),kind text,caption text,status text,
              highlighted boolean,expires_at timestamptz,created_at timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF max_rows IS NULL OR max_rows NOT BETWEEN 1 AND 10001 THEN
  RAISE EXCEPTION 'ephemeral export limit is invalid' USING ERRCODE='23514';
 END IF;
 IF NOT identity.privacy_export_session(t,c,s,sid) THEN RETURN; END IF;
 IF NOT pg_catalog.pg_input_is_valid(t,'uuid') OR NOT pg_catalog.pg_input_is_valid(s,'uuid') THEN RETURN; END IF;
 RETURN QUERY SELECT item.id,item.country,item.kind,item.caption,item.status,
  item.highlighted,item.expires_at,item.created_at
 FROM social.ephemeral_content item
 WHERE item.tenant_id=t::uuid AND item.author_identity_id=s::uuid
 ORDER BY item.country,item.created_at,item.id LIMIT max_rows;
END $$;
REVOKE ALL ON FUNCTION social.privacy_export_own_ephemeral_captions(text,text,text,char,integer) FROM PUBLIC;
GRANT USAGE ON SCHEMA social TO planext4u_identity_runtime;
GRANT EXECUTE ON FUNCTION social.privacy_export_own_ephemeral_captions(text,text,text,char,integer)
 TO planext4u_identity_runtime;
RESET ROLE;
