SET ROLE planext4u_payment_owner;
REVOKE SELECT ON payment.cash_wallet_funding_facts,payment.hosted_initialization_authority FROM planext4u_admin_runtime;
RESET ROLE;
