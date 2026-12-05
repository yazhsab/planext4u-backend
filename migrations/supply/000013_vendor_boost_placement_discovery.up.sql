SET ROLE planext4u_supply_owner;

CREATE INDEX boost_placement_rate_discovery_idx
    ON supply.boost_placement_rate_cards (tenant_id,country,duration_seconds,placement_code COLLATE "C",effective_at DESC);

CREATE FUNCTION supply.discover_vendor_boost_placements(
    p_tenant uuid,p_country text,p_vendor uuid,p_promotion uuid,p_revision bigint,p_after text
) RETURNS TABLE(result text,placement_codes text[],next_cursor text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    proposal supply.promotions%ROWTYPE;
    seconds numeric;
    checked_at timestamptz;
    found_codes text[];
BEGIN
    IF (current_setting('transaction_isolation')='read committed'
        AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_vendor,p_promotion])
        AND p_country IN ('IN','NG') AND p_revision BETWEEN 1 AND 9007199254740991
        AND (p_after='' OR p_after ~ '^[A-Z][A-Z0-9_]{0,63}$')) IS NOT TRUE THEN
        result:='INVALID'; RETURN NEXT; RETURN;
    END IF;
    IF supply.lock_approved_promotion_vendor(p_tenant,p_country,p_vendor) IS NOT TRUE THEN
        result:='FORBIDDEN'; RETURN NEXT; RETURN;
    END IF;
    SELECT p.* INTO proposal FROM supply.promotions p
    WHERE (p.tenant_id,p.country,p.vendor_identity_id,p.id)=(p_tenant,p_country,p_vendor,p_promotion)
    FOR SHARE;
    IF NOT FOUND THEN result:='NOT_FOUND'; RETURN NEXT; RETURN; END IF;
    IF proposal.revision<>p_revision THEN result:='STALE'; RETURN NEXT; RETURN; END IF;
    IF (proposal.kind='BOOST' AND proposal.status='REVIEW_APPROVED'
        AND proposal.review_reason_code='PLANNING_APPROVED' AND proposal.revision=3) IS NOT TRUE THEN
        result:='UNREVIEWED'; RETURN NEXT; RETURN;
    END IF;

    result:='OK';
    placement_codes:=ARRAY[]::text[];
    checked_at:=clock_timestamp();
    IF NOT isfinite(proposal.starts_at) OR NOT isfinite(proposal.ends_at) OR proposal.starts_at<=checked_at THEN
        RETURN NEXT; RETURN;
    END IF;
    seconds:=extract(epoch FROM (proposal.ends_at-proposal.starts_at));
    IF seconds<1 OR seconds>2147483647 OR seconds<>trunc(seconds) THEN RETURN NEXT; RETURN; END IF;

    -- Keep only the current revision of each placement before filtering terms.
    -- A paused or expired latest revision cannot uncover an older rate.
    SELECT array_agg(candidate.code ORDER BY candidate.code COLLATE "C") INTO found_codes
    FROM (
        SELECT latest.code FROM (
            SELECT DISTINCT ON (r.placement_code COLLATE "C") r.placement_code COLLATE "C" AS code,
                r.state,r.expires_at,r.currency,r.price_minor
            FROM supply.boost_placement_rate_cards r
            WHERE (r.tenant_id,r.country,r.duration_seconds)=(p_tenant,p_country,seconds::integer)
              AND r.placement_code COLLATE "C">p_after COLLATE "C" AND r.effective_at<=checked_at
            ORDER BY r.placement_code COLLATE "C",r.effective_at DESC
        ) latest
        WHERE latest.state='AVAILABLE' AND latest.expires_at>checked_at AND latest.currency=proposal.currency
          AND latest.price_minor<=proposal.budget_minor
        ORDER BY latest.code COLLATE "C" LIMIT 21
    ) candidate;
    IF found_codes IS NOT NULL THEN
        placement_codes:=found_codes[1:20];
        IF cardinality(found_codes)>20 THEN next_cursor:=found_codes[20]; END IF;
    END IF;
    RETURN NEXT;
END
$$;
REVOKE ALL ON FUNCTION supply.discover_vendor_boost_placements(uuid,text,uuid,uuid,bigint,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION supply.discover_vendor_boost_placements(uuid,text,uuid,uuid,bigint,text) TO planext4u_supply_runtime;

RESET ROLE;
