SET ROLE planext4u_social_owner;
DROP INDEX social.recipient_name_prefix_idx;
DROP INDEX social.recipient_handle_prefix_idx;
DROP FUNCTION social.recipient_lookup_key(text);
RESET ROLE;
