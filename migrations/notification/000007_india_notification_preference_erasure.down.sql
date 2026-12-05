SET ROLE planext4u_notification_owner;
DROP FUNCTION notification.india_preference_erasure_ready();
DROP FUNCTION notification.execute_india_preference_erasure(uuid,text,text,bigint,uuid,text);
GRANT EXECUTE ON FUNCTION notification.execute_preference_erasure(uuid,text,text,bigint,uuid,text) TO planext4u_admin_runtime;
RESET ROLE;
