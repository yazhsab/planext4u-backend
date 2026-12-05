SET ROLE planext4u_food_owner;
DROP TRIGGER supplier_source_mutation ON food.orders;
DROP FUNCTION food.lock_supplier_source_mutation();
RESET ROLE;
