SET ROLE planext4u_social_owner;
DROP TRIGGER ephemeral_content_scope_guard ON social.ephemeral_content;
DROP FUNCTION social.guard_ephemeral_content_scope();
DROP TRIGGER direct_message_scope_guard ON social.direct_messages;
DROP FUNCTION social.guard_direct_message_scope();
DROP TRIGGER media_job_owner_immutable ON social.media_jobs;
DROP FUNCTION social.guard_media_job_owner_immutable();
RESET ROLE;
