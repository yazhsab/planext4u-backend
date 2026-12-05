SET ROLE planext4u_supply_owner;

CREATE FUNCTION supply.publish_approved_vendor_boost_rate(
    p_tenant uuid,p_country text,p_rate uuid,p_change text,p_requester uuid,p_approver uuid
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    terms jsonb;
    placement text;
    duration integer;
    expected_revision bigint;
    effective timestamptz;
    prior_revision bigint;
    prior_effective timestamptz;
BEGIN
    IF (current_setting('transaction_isolation')='read committed' AND p_country IN ('IN','NG')) IS NOT TRUE THEN
        RETURN 'INVALID';
    END IF;
    terms:=admin.approved_vendor_boost_rate(p_tenant,p_country,p_rate,p_change,p_requester,p_approver);
    IF terms IS NULL THEN RETURN 'FORBIDDEN'; END IF;
    IF (jsonb_typeof(terms)='object'
        AND terms ?& ARRAY['placement_code','duration_seconds','expected_revision','state','currency','effective_at','evidence_sha256']
        AND terms-ARRAY['placement_code','duration_seconds','expected_revision','state','currency','effective_at','evidence_sha256','price_minor','expires_at']='{}'::jsonb
        AND ((terms->>'state'='AVAILABLE' AND jsonb_typeof(terms->'price_minor')='number'
              AND jsonb_typeof(terms->'expires_at')='string')
          OR (terms->>'state'='PAUSED' AND NOT (terms ?| ARRAY['price_minor','expires_at'])))
        AND jsonb_typeof(terms->'expected_revision')='number'
        AND jsonb_typeof(terms->'effective_at')='string'
        AND jsonb_typeof(terms->'duration_seconds')='number') IS NOT TRUE THEN
        RETURN 'INVALID';
    END IF;

    placement:=terms->>'placement_code';
    duration:=(terms->>'duration_seconds')::integer;
    expected_revision:=(terms->>'expected_revision')::bigint;
    effective:=(terms->>'effective_at')::timestamptz;
    IF (placement ~ '^[A-Z][A-Z0-9_]{0,63}$' AND duration>0
        AND expected_revision BETWEEN 0 AND 9007199254740990 AND isfinite(effective)) IS NOT TRUE THEN
        RETURN 'INVALID';
    END IF;

    PERFORM pg_advisory_xact_lock(hashtextextended(format('supply-boost-rate:%s:%s:%s:%s',
        p_tenant,p_country,placement,duration),0));
    SELECT r.revision,r.effective_at INTO prior_revision,prior_effective
    FROM supply.boost_placement_rate_cards r
    WHERE (r.tenant_id,r.country,r.placement_code,r.duration_seconds)=(p_tenant,p_country,placement,duration)
    ORDER BY r.revision DESC LIMIT 1;
    IF expected_revision<>COALESCE(prior_revision,0) OR effective<=clock_timestamp()
        OR (prior_effective IS NOT NULL AND effective<=prior_effective) THEN
        RETURN 'CONFLICT';
    END IF;

    INSERT INTO supply.boost_placement_rate_cards (id,tenant_id,country,placement_code,duration_seconds,
        revision,state,currency,price_minor,effective_at,expires_at,evidence_sha256)
    VALUES (p_rate,p_tenant,p_country,placement,duration,expected_revision+1,terms->>'state',
        terms->>'currency',(terms->>'price_minor')::bigint,effective,(terms->>'expires_at')::timestamptz,
        terms->>'evidence_sha256');
    RETURN 'OK';
EXCEPTION
    WHEN unique_violation THEN RETURN 'CONFLICT';
    WHEN check_violation OR not_null_violation OR invalid_text_representation OR numeric_value_out_of_range
        OR invalid_datetime_format OR datetime_field_overflow THEN RETURN 'INVALID';
END
$$;
REVOKE ALL ON FUNCTION supply.publish_approved_vendor_boost_rate(uuid,text,uuid,text,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION supply.publish_approved_vendor_boost_rate(uuid,text,uuid,text,uuid,uuid) TO planext4u_admin_runtime;

CREATE FUNCTION supply.vendor_boost_rate_governance_ready() RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT to_regclass('supply.boost_placement_rate_cards') IS NOT NULL
       AND COALESCE(has_function_privilege(current_user,
            to_regprocedure('admin.approved_vendor_boost_rate(uuid,text,uuid,text,uuid,uuid)'), 'EXECUTE'),false);
$$;
REVOKE ALL ON FUNCTION supply.vendor_boost_rate_governance_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION supply.vendor_boost_rate_governance_ready() TO planext4u_admin_runtime;

CREATE FUNCTION supply.vendor_boost_rate_head(
    p_tenant uuid,p_country text,p_placement text,p_duration integer
) RETURNS TABLE (
    id uuid,revision bigint,state text,currency text,price_minor bigint,
    effective_at timestamptz,expires_at timestamptz,evidence_sha256 text
) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT r.id,r.revision,r.state,r.currency,r.price_minor,r.effective_at,r.expires_at,r.evidence_sha256
    FROM supply.boost_placement_rate_cards r
    WHERE (r.tenant_id,r.country,r.placement_code,r.duration_seconds)=(p_tenant,p_country,p_placement,p_duration)
        AND p_country IN ('IN','NG') AND p_placement ~ '^[A-Z][A-Z0-9_]{0,63}$' AND p_duration>0
    ORDER BY r.revision DESC LIMIT 1;
$$;
REVOKE ALL ON FUNCTION supply.vendor_boost_rate_head(uuid,text,text,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION supply.vendor_boost_rate_head(uuid,text,text,integer) TO planext4u_admin_runtime;

RESET ROLE;
