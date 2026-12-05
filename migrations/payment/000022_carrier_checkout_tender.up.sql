SET ROLE planext4u_payment_owner;

-- Wallet checks current pool backing without exposing provider credentials.
GRANT SELECT ON payment.cash_wallet_funding_facts,payment.hosted_initialization_authority TO planext4u_wallet_owner;

CREATE FUNCTION payment.verify_carrier_checkout_payment(
    p_tenant uuid,p_country text,p_customer uuid,p_intent uuid,p_client_key text,p_payment uuid,
    p_method text,p_amount bigint,p_currency text,p_expires timestamptz
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE reference text; command_key text; proof text; zero_byte bytea:=decode('00','hex');
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_intent,p_payment])) IS NOT TRUE
        OR (p_client_key ~ '^[A-Za-z0-9._:-]{16,128}$') IS NOT TRUE
        OR (isfinite(p_expires) AND p_amount BETWEEN 0 AND 9007199254740991) IS NOT TRUE
    THEN RETURN NULL; END IF;
    reference:='checkout-'||left(encode(sha256(convert_to(p_tenant::text,'UTF8')||zero_byte||
        convert_to(p_country,'UTF8')||zero_byte||convert_to(p_customer::text,'UTF8')||zero_byte||convert_to(p_client_key,'UTF8')),'hex'),16);
    command_key:='place-payment-'||left(encode(sha256(convert_to(p_intent::text,'UTF8')),'hex'),16);
    IF p_method='WALLET' AND p_amount=0 THEN
        RETURN payment.saved_address_checkout_wallet_marker_fingerprint(p_tenant,p_country,p_customer,
            p_intent,p_client_key,p_payment,p_currency,p_expires,clock_timestamp());
    END IF;
    IF NOT EXISTS (SELECT 1 FROM payment.payments p JOIN payment.initialization_authorizations i ON i.payment_id=p.id
        WHERE p.id=p_payment AND p.idempotency_key=command_key AND i.expires_at=p_expires) THEN RETURN NULL; END IF;
    SELECT captured.capture_sha256 INTO proof FROM payment.verify_carrier_prepaid_product_capture(
        p_tenant,p_country,p_customer,p_payment,reference,p_method,p_amount,p_currency) captured;
    RETURN proof;
END $$;
REVOKE ALL ON FUNCTION payment.verify_carrier_checkout_payment(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION payment.verify_carrier_checkout_payment(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz)
    TO planext4u_commerce_owner;
RESET ROLE;
