SET ROLE planext4u_supply_owner;
DROP FUNCTION supply.pending_vendor_bank_replacements(uuid,text,uuid,integer);
DROP INDEX supply.vendor_bank_replacement_pending_queue;
RESET ROLE;
