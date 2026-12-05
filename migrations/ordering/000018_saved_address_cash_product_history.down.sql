SET ROLE planext4u_ordering_owner;
DROP FUNCTION ordering.saved_address_cash_product_history(uuid,text,uuid,timestamptz);
DROP FUNCTION ordering.saved_address_cash_allocations_conserved(jsonb);
RESET ROLE;
