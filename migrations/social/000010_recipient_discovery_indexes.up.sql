SET ROLE planext4u_social_owner;
CREATE FUNCTION social.recipient_lookup_key(value text) RETURNS text
 LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT lower(regexp_replace(btrim(value),'[[:space:]]+',' ','g')) COLLATE "C"
$$;
REVOKE ALL ON FUNCTION social.recipient_lookup_key(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION social.recipient_lookup_key(text) TO planext4u_social_runtime;
CREATE INDEX recipient_handle_prefix_idx ON social.profiles(tenant_id,country,(lower(handle) COLLATE "C") text_pattern_ops,identity_id);
CREATE INDEX recipient_name_prefix_idx ON social.profiles(tenant_id,country,(social.recipient_lookup_key(display_name)) text_pattern_ops,identity_id);
COMMENT ON FUNCTION social.recipient_lookup_key(text) IS 'Literal recipient display-name prefix normalization. No reward, telemetry, contact, private profile or messaging permission authority.';
RESET ROLE;
