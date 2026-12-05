SET ROLE planext4u_bankverification_owner;

ALTER TABLE bankverification.sessions
  ADD COLUMN verified_holder_name text,
  ADD COLUMN verified_last4 text,
  ADD COLUMN verified_ifsc text,
  ADD CONSTRAINT vendor_replacement_evidence_shape CHECK (
    (verified_holder_name IS NULL AND verified_last4 IS NULL AND verified_ifsc IS NULL)
    OR (
      application_role='VENDOR' AND status='VERIFIED'
      AND provider_id IS NOT NULL AND destination_reference ~ '^[A-Za-z0-9._:-]{8,160}$'
      AND verified_holder_name IS NOT NULL AND char_length(verified_holder_name) BETWEEN 2 AND 120
      AND verified_last4 IS NOT NULL AND verified_last4 ~ '^[0-9]{4}$'
      AND verified_ifsc IS NOT NULL AND verified_ifsc ~ '^[A-Z]{4}0[A-Z0-9]{6}$'
    )
  );

CREATE FUNCTION bankverification.lock_vendor_bank_replacement_evidence(
    p_tenant uuid, p_country text, p_vendor uuid, p_reference text, p_expected_name text
) RETURNS TABLE(verification_session_id uuid, binding_sha256 text, holder_name text, last4 text, ifsc text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    evidence bankverification.sessions%ROWTYPE;
    observed_now timestamptz;
BEGIN
    SELECT s.* INTO evidence FROM bankverification.sessions s
    WHERE p_country='IN' AND s.tenant_id=p_tenant AND s.country=p_country
      AND s.subject_id=p_vendor AND s.application_role='VENDOR'
      AND s.reference=p_reference AND s.expected_name=p_expected_name
      AND s.status='VERIFIED' AND s.verified_holder_name IS NOT NULL
    FOR SHARE OF s;
    observed_now := clock_timestamp();
    IF NOT FOUND OR evidence.updated_at < observed_now-interval '15 minutes'
      OR evidence.updated_at > observed_now+interval '1 minute' THEN
        RETURN;
    END IF;
    RETURN QUERY SELECT evidence.id,encode(sha256(convert_to(jsonb_build_array(
        evidence.id::text,evidence.provider_id,evidence.destination_reference,evidence.verified_holder_name,
        evidence.verified_last4,evidence.verified_ifsc)::text,'UTF8')),'hex'),
        evidence.verified_holder_name,evidence.verified_last4,evidence.verified_ifsc;
END;
$$;
REVOKE ALL ON FUNCTION bankverification.lock_vendor_bank_replacement_evidence(uuid,text,uuid,text,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA bankverification TO planext4u_supply_owner;
GRANT EXECUTE ON FUNCTION bankverification.lock_vendor_bank_replacement_evidence(uuid,text,uuid,text,text) TO planext4u_supply_owner;

COMMENT ON COLUMN bankverification.sessions.verified_last4 IS 'Masked vendor-owned evidence for independently approved bank replacement. Never a full account number.';
RESET ROLE;
