SET ROLE planext4u_identity_owner;
REVOKE SELECT ON identity.franchise_license_holders FROM planext4u_bankverification_runtime;
RESET ROLE;
