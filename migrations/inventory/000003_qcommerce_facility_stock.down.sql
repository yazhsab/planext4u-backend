SET ROLE planext4u_inventory_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM inventory.facility_commands) OR EXISTS(SELECT 1 FROM inventory.facility_reservation_sources)
 OR EXISTS(SELECT 1 FROM inventory.facility_stock_ledger) OR EXISTS(SELECT 1 FROM inventory.facility_stock WHERE available_quantity>0) THEN
 RAISE EXCEPTION 'facility stock/audit history requires archival before rollback'; END IF; END $$;
DROP TABLE inventory.facility_stock_ledger,inventory.facility_history,inventory.facility_movements,inventory.facility_commands,
 inventory.facility_reservation_sources,inventory.facility_stock,inventory.facilities;
DROP INDEX inventory.inventory_reservation_scoped_id;
RESET ROLE;
