SET ROLE planext4u_identity_owner;
REVOKE EXECUTE ON FUNCTION identity.participant_is_operational(text,text,text) FROM planext4u_supply_owner;
REVOKE USAGE ON SCHEMA identity FROM planext4u_supply_owner;
RESET ROLE;
