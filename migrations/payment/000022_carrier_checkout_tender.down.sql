-- New tender bindings must retain their original financial verifier.
SET ROLE planext4u_fulfillment_owner;
DO $$ DECLARE used boolean; BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('carrier-checkout-funding-cohort-v1',0));
    IF to_regprocedure('fulfillment.carrier_checkout_funding_used()') IS NOT NULL THEN
        EXECUTE 'SELECT fulfillment.carrier_checkout_funding_used()' INTO used;
        IF used THEN RAISE check_violation USING MESSAGE='carrier checkout funding history requires roll-forward repair'; END IF;
    END IF;
END $$;
SET ROLE planext4u_payment_owner;

DROP FUNCTION payment.verify_carrier_checkout_payment(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz);
REVOKE SELECT ON payment.cash_wallet_funding_facts,payment.hosted_initialization_authority FROM planext4u_wallet_owner;
RESET ROLE;
