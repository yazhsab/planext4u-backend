SET ROLE planext4u_wallet_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM wallet.ledger_entries WHERE entry_type='CREDIT' AND category='ENGAGEMENT_REWARD' AND source_reference LIKE 'social-creator:%')THEN RAISE EXCEPTION 'cannot remove actual creator credit authority';END IF;END $$;
DROP VIEW wallet.social_creator_credit_receipts;
RESET ROLE;
