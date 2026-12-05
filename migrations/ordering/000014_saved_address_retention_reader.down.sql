SET ROLE planext4u_ordering_owner;
DROP TRIGGER order_saved_address_scope_fence ON ordering.orders;
DROP FUNCTION ordering.fence_saved_address_source();
DROP FUNCTION ordering.saved_address_history_retained(uuid,text,uuid);
REVOKE USAGE ON SCHEMA ordering FROM planext4u_commerce_owner;
RESET ROLE;
