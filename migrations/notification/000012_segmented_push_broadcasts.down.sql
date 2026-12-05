SET ROLE planext4u_notification_owner;
DO $$BEGIN
 IF EXISTS(SELECT 1 FROM notification.segmented_push) THEN
    RAISE EXCEPTION 'segmented push approval and delivery history must be retained';
 END IF;
END$$;
DROP FUNCTION notification.admin_segmented_push(uuid,text,uuid,integer);
DROP FUNCTION notification.apply_segmented_push(uuid,text,text,uuid,uuid);
DROP FUNCTION notification.mark_segmented_push_dispatch(uuid,uuid,uuid,uuid);
DROP TABLE notification.segmented_push_targets;
DROP TABLE notification.segmented_push;
ALTER TABLE notification.deliveries DROP COLUMN segmented_push_dispatched_at;
RESET ROLE;
