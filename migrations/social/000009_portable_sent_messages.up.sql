SET ROLE planext4u_social_owner;

-- The sender can export authored text without the conversation, recipient or
-- voice asset. A live source session remains required in the same snapshot.
CREATE FUNCTION social.privacy_export_own_sent_messages(t text,s text,sid text,c char(2),max_rows integer)
RETURNS TABLE(id uuid,country char(2),body text,status text,created_at timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF max_rows IS NULL OR max_rows NOT BETWEEN 1 AND 10001 THEN
  RAISE EXCEPTION 'message export limit is invalid' USING ERRCODE='23514';
 END IF;
 IF NOT identity.privacy_export_session(t,c,s,sid) THEN RETURN; END IF;
 IF NOT pg_catalog.pg_input_is_valid(t,'uuid') OR NOT pg_catalog.pg_input_is_valid(s,'uuid') THEN RETURN; END IF;
 RETURN QUERY SELECT message.id,message.country,message.body,message.status,message.created_at
 FROM social.direct_messages message
 WHERE message.tenant_id=t::uuid AND message.sender_identity_id=s::uuid
   AND message.voice_media_job_id IS NULL
 ORDER BY message.country,message.created_at,message.id LIMIT max_rows;
END $$;
REVOKE ALL ON FUNCTION social.privacy_export_own_sent_messages(text,text,text,char,integer) FROM PUBLIC;
GRANT USAGE ON SCHEMA social TO planext4u_identity_runtime;
GRANT EXECUTE ON FUNCTION social.privacy_export_own_sent_messages(text,text,text,char,integer)
 TO planext4u_identity_runtime;
RESET ROLE;
