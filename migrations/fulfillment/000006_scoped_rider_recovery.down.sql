SET ROLE planext4u_fulfillment_owner;
-- Refuse rollback after this runtime has accepted new recovery/location state.
-- Dropping it would lose delivery commands. Reconcile/drain before rollback.
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM fulfillment.scoped_offline_commands WHERE request_fingerprint IS NOT NULL)
 OR EXISTS (SELECT 1 FROM fulfillment.scoped_rider_locations n LEFT JOIN fulfillment.rider_locations o
  ON o.rider_identity_id=n.rider_identity_id AND o.tenant_id=n.tenant_id AND o.country=n.country
  WHERE o.rider_identity_id IS NULL OR n.sequence<>o.sequence OR n.updated_at<>o.updated_at)
 THEN RAISE EXCEPTION 'scoped rider runtime contains new state; reconcile before rollback'; END IF;
END $$;
DROP TABLE fulfillment.scoped_offline_commands;
DROP TABLE fulfillment.scoped_rider_locations;
RESET ROLE;
