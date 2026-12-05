DO $$ BEGIN
  IF EXISTS(SELECT 1 FROM payment.wallet_refund_receipts) THEN
    RAISE EXCEPTION 'cannot discard confirmed wallet refund evidence';
  END IF;
END $$;
DROP TABLE payment.wallet_refund_receipts;
