SET ROLE planext4u_supply_owner;

CREATE INDEX vendor_bank_replacement_pending_queue
    ON supply.vendor_bank_replacement_requests(tenant_id,country,created_at DESC,id DESC)
    WHERE status='PENDING_APPROVAL';

-- The cursor is an immutable proposal in this same scope. It remains a valid
-- position after cancellation or approval removes it from the pending queue.
CREATE FUNCTION supply.pending_vendor_bank_replacements(p_tenant uuid,p_country text,p_before uuid,p_fetch integer)
RETURNS jsonb LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    WITH anchor AS (
        SELECT r.created_at,r.id FROM supply.vendor_bank_replacement_requests r
        WHERE r.tenant_id=p_tenant AND r.country=p_country::char(2) AND r.id=p_before
        UNION ALL
        SELECT 'infinity'::timestamptz,'ffffffff-ffff-ffff-ffff-ffffffffffff'::uuid WHERE p_before IS NULL
    )
    SELECT CASE WHEN p_tenant IS NULL OR p_country IS DISTINCT FROM 'IN'
        OR p_fetch IS NULL OR p_fetch NOT BETWEEN 1 AND 51
        OR NOT EXISTS (SELECT 1 FROM anchor) THEN NULL
    ELSE (
        SELECT COALESCE(jsonb_agg(jsonb_strip_nulls(jsonb_build_object(
            'id',page.id,'vendor_id',page.vendor_id,
            'expected_application_revision',page.expected_application_revision,
            'current_application_revision',page.current_application_revision,
            'status',page.status,'candidate_last4',page.candidate_last4,'current_last4',page.current_last4,
            'created_at',page.created_at,'updated_at',page.updated_at
        )) ORDER BY page.created_at DESC,page.id DESC),'[]'::jsonb)
        FROM (
            SELECT r.id,r.vendor_id,r.expected_application_revision,a.revision AS current_application_revision,
                r.status,r.candidate_last4,r.current_last4,r.created_at,r.updated_at
            FROM supply.vendor_bank_replacement_requests r
            JOIN supply.vendor_applications a
                ON a.tenant_id=r.tenant_id AND a.country=r.country AND a.vendor_identity_id=r.vendor_id
            WHERE r.tenant_id=p_tenant AND r.country=p_country::char(2) AND r.status='PENDING_APPROVAL'
                AND (r.created_at,r.id) < (SELECT anchor.created_at,anchor.id FROM anchor)
            ORDER BY r.created_at DESC,r.id DESC LIMIT p_fetch
        ) page
    ) END;
$$;

REVOKE ALL ON FUNCTION supply.pending_vendor_bank_replacements(uuid,text,uuid,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION supply.pending_vendor_bank_replacements(uuid,text,uuid,integer) TO planext4u_admin_runtime;
RESET ROLE;
