SET ROLE planext4u_identity_owner;
DO $$BEGIN
 IF EXISTS(SELECT 1 FROM identity.account_export_jobs) THEN
  RAISE EXCEPTION 'account export jobs require compatible forward recovery and cleanup; live history cannot be dropped';
 END IF;
END $$;
DROP TABLE identity.account_export_events;
DROP TABLE identity.account_export_commands;
DROP TABLE identity.account_export_jobs;
DROP FUNCTION identity.account_export_history_guard();
DROP FUNCTION identity.account_export_session_current(text,text,text,text);
RESET ROLE;
