SET ROLE planext4u_wallet_owner;
CREATE VIEW wallet.social_creator_credit_receipts AS
 SELECT id,tenant_id,country,customer_identity_id,idempotency_key,source_reference,delta_points,original_expiry_at,created_at
 FROM wallet.ledger_entries WHERE entry_type='CREDIT' AND category='ENGAGEMENT_REWARD' AND source_reference LIKE 'social-creator:%';
GRANT USAGE ON SCHEMA wallet TO planext4u_social_owner;
GRANT SELECT ON wallet.social_creator_credit_receipts TO planext4u_social_owner;
COMMENT ON VIEW wallet.social_creator_credit_receipts IS 'Actual immutable creator credit receipts only, for social-owner atomic claim acknowledgement; no balance, device, purchased points or other customer ledger exposure.';
RESET ROLE;
