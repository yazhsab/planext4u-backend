SET ROLE planext4u_identity_owner;
GRANT USAGE ON SCHEMA identity TO planext4u_supply_owner;
GRANT EXECUTE ON FUNCTION identity.participant_is_operational(text,text,text) TO planext4u_supply_owner;
RESET ROLE;
