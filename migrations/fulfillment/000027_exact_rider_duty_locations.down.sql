SET ROLE planext4u_fulfillment_owner;

LOCK TABLE fulfillment.scoped_rider_locations IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM fulfillment.scoped_rider_locations WHERE duty_session_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot discard recorded rider duty location attribution';
    END IF;
END $$;

DROP VIEW fulfillment.operational_rider_locations;
ALTER TABLE fulfillment.scoped_rider_locations DROP COLUMN duty_session_id;
ALTER TABLE fulfillment.duty_sessions DROP CONSTRAINT duty_sessions_exact_scope_key;
RESET ROLE;
