SET ROLE planext4u_configuration_owner;
DROP TABLE configuration.supplier_settlement_heads;
DROP FUNCTION configuration.lock_supplier_policy_mutation();
DROP TABLE configuration.supplier_settlement_policies;
DROP TABLE configuration.supplier_settlement_commands;
RESET ROLE;
