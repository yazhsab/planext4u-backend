SET ROLE planext4u_supply_owner;

-- These owner-provisioned rate cards describe a fixed placement package.
-- An empty scope has no quote. No rates, placement inventory or funding are
-- seeded, and no application role can publish or change rate cards.
CREATE TABLE supply.boost_placement_rate_cards (
    id uuid PRIMARY KEY CHECK (id <> '00000000-0000-0000-0000-000000000000'),
    tenant_id uuid NOT NULL CHECK (tenant_id <> '00000000-0000-0000-0000-000000000000'),
    country text NOT NULL CHECK (country IN ('IN', 'NG')),
    placement_code text NOT NULL CHECK (placement_code ~ '^[A-Z][A-Z0-9_]{0,63}$'),
    duration_seconds integer NOT NULL CHECK (duration_seconds > 0),
    revision bigint NOT NULL CHECK (revision BETWEEN 1 AND 9007199254740991),
    state text NOT NULL CHECK (state IN ('AVAILABLE', 'PAUSED')),
    currency text NOT NULL,
    price_minor bigint,
    effective_at timestamptz NOT NULL CHECK (isfinite(effective_at)),
    expires_at timestamptz,
    evidence_sha256 text NOT NULL CHECK (evidence_sha256 ~ '^[0-9a-f]{64}$' AND evidence_sha256 <> repeat('0',64)),
    UNIQUE (tenant_id, country, placement_code, duration_seconds, revision),
    UNIQUE (tenant_id, country, placement_code, duration_seconds, effective_at),
    CHECK ((country, currency) IN (('IN', 'INR'), ('NG', 'NGN'))),
    CHECK ((state='AVAILABLE' AND price_minor IS NOT NULL AND price_minor BETWEEN 1 AND 9007199254740991
                AND expires_at IS NOT NULL AND isfinite(expires_at) AND expires_at>effective_at)
        OR (state='PAUSED' AND price_minor IS NULL AND expires_at IS NULL))
);
REVOKE ALL ON supply.boost_placement_rate_cards FROM PUBLIC,planext4u_supply_runtime,planext4u_transaction_runtime,planext4u_admin_runtime;

CREATE FUNCTION supply.guard_boost_placement_rate_card()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE
    prior_revision bigint;
    prior_effective timestamptz;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'boost rate card history is append-only' USING ERRCODE='23514';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended(format('supply-boost-rate:%s:%s:%s:%s',
        NEW.tenant_id,NEW.country,NEW.placement_code,NEW.duration_seconds),0));
    SELECT r.revision,r.effective_at INTO prior_revision,prior_effective
    FROM supply.boost_placement_rate_cards r
    WHERE (r.tenant_id,r.country,r.placement_code,r.duration_seconds)=
        (NEW.tenant_id,NEW.country,NEW.placement_code,NEW.duration_seconds)
    ORDER BY r.revision DESC LIMIT 1;
    IF NEW.revision IS DISTINCT FROM COALESCE(prior_revision,0)+1
       OR NEW.effective_at < statement_timestamp()
       OR (prior_effective IS NOT NULL AND NEW.effective_at<=prior_effective) THEN
        RAISE EXCEPTION 'boost rate card needs the next prospective revision' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END
$$;
REVOKE ALL ON FUNCTION supply.guard_boost_placement_rate_card() FROM PUBLIC;
CREATE TRIGGER boost_rate_card_append_only
    BEFORE INSERT OR UPDATE OR DELETE ON supply.boost_placement_rate_cards
    FOR EACH ROW EXECUTE FUNCTION supply.guard_boost_placement_rate_card();
CREATE TRIGGER boost_rate_card_no_truncate
    BEFORE TRUNCATE ON supply.boost_placement_rate_cards
    FOR EACH STATEMENT EXECUTE FUNCTION supply.guard_boost_placement_rate_card();
ALTER TABLE supply.boost_placement_rate_cards ENABLE ALWAYS TRIGGER boost_rate_card_append_only;
ALTER TABLE supply.boost_placement_rate_cards ENABLE ALWAYS TRIGGER boost_rate_card_no_truncate;

CREATE FUNCTION supply.quote_vendor_boost_placement(
    p_tenant uuid,p_country text,p_vendor uuid,p_promotion uuid,p_revision bigint,p_placement text
) RETURNS TABLE(result text,rate_id uuid,rate_revision bigint,price_minor bigint,currency text,
                starts_at timestamptz,ends_at timestamptz,valid_until timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    proposal supply.promotions%ROWTYPE;
    rate supply.boost_placement_rate_cards%ROWTYPE;
    seconds numeric;
    duration integer;
    checked_at timestamptz;
    next_effective timestamptz;
BEGIN
    IF (current_setting('transaction_isolation')='read committed'
        AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_vendor,p_promotion])
        AND p_country IN ('IN','NG') AND p_revision BETWEEN 1 AND 9007199254740991
        AND p_placement ~ '^[A-Z][A-Z0-9_]{0,63}$') IS NOT TRUE THEN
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

    result:='UNAVAILABLE';
    IF NOT isfinite(proposal.starts_at) OR NOT isfinite(proposal.ends_at) THEN RETURN NEXT; RETURN; END IF;
    seconds:=extract(epoch FROM (proposal.ends_at-proposal.starts_at));
    IF seconds<1 OR seconds>2147483647 OR seconds<>trunc(seconds) THEN RETURN NEXT; RETURN; END IF;
    duration:=seconds::integer;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended(format('supply-boost-rate:%s:%s:%s:%s',
        p_tenant,p_country,p_placement,duration),0));
    checked_at:=clock_timestamp();
    IF proposal.starts_at<=checked_at THEN RETURN NEXT; RETURN; END IF;
    SELECT r.* INTO rate FROM supply.boost_placement_rate_cards r
    WHERE (r.tenant_id,r.country,r.placement_code,r.duration_seconds)=(p_tenant,p_country,p_placement,duration)
      AND r.effective_at<=checked_at
    ORDER BY r.effective_at DESC LIMIT 1;
    IF NOT FOUND OR rate.state<>'AVAILABLE' OR rate.expires_at<=checked_at OR rate.currency<>proposal.currency
        OR rate.price_minor>proposal.budget_minor THEN RETURN NEXT; RETURN; END IF;

    SELECT min(r.effective_at) INTO next_effective FROM supply.boost_placement_rate_cards r
    WHERE (r.tenant_id,r.country,r.placement_code,r.duration_seconds)=(p_tenant,p_country,p_placement,duration)
      AND r.effective_at>checked_at;
    result:='AVAILABLE';
    rate_id:=rate.id;
    rate_revision:=rate.revision;
    price_minor:=rate.price_minor;
    currency:=rate.currency;
    starts_at:=proposal.starts_at;
    ends_at:=proposal.ends_at;
    valid_until:=least(rate.expires_at,proposal.starts_at,next_effective);
    RETURN NEXT;
END
$$;
REVOKE ALL ON FUNCTION supply.quote_vendor_boost_placement(uuid,text,uuid,uuid,bigint,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION supply.quote_vendor_boost_placement(uuid,text,uuid,uuid,bigint,text) TO planext4u_supply_runtime;

RESET ROLE;
