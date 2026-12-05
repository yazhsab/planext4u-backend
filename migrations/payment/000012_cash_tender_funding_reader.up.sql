SET ROLE planext4u_payment_owner;
GRANT SELECT ON payment.cash_wallet_funding_facts,payment.hosted_initialization_authority TO planext4u_admin_runtime;
RESET ROLE;
