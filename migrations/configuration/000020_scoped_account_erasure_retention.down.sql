SET ROLE planext4u_configuration_owner;
DROP FUNCTION configuration.saved_address_geography_retained(uuid,text,uuid,uuid[]);
DROP FUNCTION configuration.scoped_account_erasure_retention_days(uuid,text,text,bigint,uuid,text,text);
RESET ROLE;
