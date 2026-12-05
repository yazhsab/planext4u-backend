SET ROLE planext4u_fulfillment_owner;
DROP FUNCTION fulfillment.vendor_bank_replacement_is_idle(uuid,text,uuid);
REVOKE USAGE ON SCHEMA fulfillment FROM planext4u_supply_owner;
DROP INDEX fulfillment.settlement_vendor_destination_holds;
RESET ROLE;
