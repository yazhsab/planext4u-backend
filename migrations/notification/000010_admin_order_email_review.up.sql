SET ROLE planext4u_notification_owner;

CREATE INDEX notification_order_email_review_idx ON notification.deliveries
    (tenant_id, created_at DESC, id DESC)
    WHERE country = 'IN' AND channel = 'EMAIL' AND purpose = 'TRANSACTIONAL'
      AND template_key = 'order-confirmation';

CREATE FUNCTION notification.admin_order_email_deliveries(
    p_tenant uuid, p_country text, p_order uuid, p_delivery uuid,
    p_status text, p_cursor uuid, p_limit integer
)
RETURNS TABLE (
    id uuid, status text, reason text, resend_message_id text, needs_review boolean,
    created_at timestamptz, updated_at timestamptz
)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
    WITH anchor AS (
        SELECT d.created_at, d.id
        FROM notification.deliveries d
        WHERE d.id = p_cursor AND d.tenant_id = p_tenant AND d.country = 'IN'
          AND d.channel = 'EMAIL' AND d.purpose = 'TRANSACTIONAL'
          AND d.template_key = 'order-confirmation'
    ), page AS (
        SELECT d.id, d.tenant_id, d.status, d.last_error_code, d.suppression_reason,
               d.resend_reference, d.provider_message_id, d.created_at, d.updated_at
        FROM notification.deliveries d
        WHERE p_country = 'IN' AND p_limit BETWEEN 1 AND 51
          AND d.tenant_id = p_tenant AND d.country = 'IN'
          AND d.channel = 'EMAIL' AND d.purpose = 'TRANSACTIONAL'
          AND d.template_key = 'order-confirmation'
          AND (p_delivery IS NULL OR d.id = p_delivery)
          -- Same canonical key as notification.OrderNotifier.queueConfirmation.
          AND (p_order IS NULL OR d.idempotency_key = 'order-email-' ||
               left(encode(sha256(convert_to('order-email:' || p_tenant::text || ':' || p_order::text, 'UTF8')), 'hex'), 32))
          AND (p_status IS NULL OR d.status = p_status)
          AND (p_cursor IS NULL OR (d.created_at, d.id) < (SELECT a.created_at, a.id FROM anchor a))
        ORDER BY d.created_at DESC, d.id DESC
        LIMIT CASE WHEN p_limit BETWEEN 1 AND 51 THEN p_limit ELSE 0 END
    )
    SELECT d.id, d.status,
           CASE
               WHEN d.status = 'SUPPRESSED' AND d.suppression_reason IN
                   ('VERIFIED_EMAIL_UNAVAILABLE', 'PREFERENCE_DISABLED', 'CONSENT_NOT_GRANTED')
                 THEN d.suppression_reason
               WHEN d.last_error_code IN (
                   'CONTACTABILITY_AUTHORITY_UNAVAILABLE', 'DELIVERY_LEASE_EXPIRED', 'INVALID_MESSAGE', 'PROVIDER_AUTH_FAILED',
                   'PROVIDER_FAILED', 'PROVIDER_INVALID_RESPONSE', 'PROVIDER_NOT_CONFIGURED',
                   'PROVIDER_REJECTED', 'PROVIDER_RESULT_UNKNOWN', 'RATE_LIMITED',
                   'RESEND_BOUNCED', 'RESEND_FAILED', 'RESEND_SUPPRESSED'
               ) THEN d.last_error_code
               WHEN d.last_error_code IS NOT NULL OR d.suppression_reason IS NOT NULL THEN 'OTHER'
           END,
           CASE WHEN d.resend_reference IS NOT NULL AND
              d.provider_message_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'
              THEN d.provider_message_id END,
           COALESCE(d.last_error_code IN ('PROVIDER_RESULT_UNKNOWN', 'PROVIDER_INVALID_RESPONSE'), false)
           OR EXISTS (SELECT 1 FROM notification.resend_receipts r
               WHERE r.tenant_id = d.tenant_id AND r.delivery_id = d.id AND r.disposition = 'CONFLICT'),
           d.created_at, d.updated_at
    FROM page d
    ORDER BY d.created_at DESC, d.id DESC
$$;

CREATE FUNCTION notification.admin_order_email_receipts(
    p_tenant uuid, p_country text, p_delivery uuid, p_cursor text, p_limit integer
)
RETURNS TABLE (id text, event_type text, projected_status text, disposition text, occurred_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
    WITH anchor AS (
        SELECT r.occurred_at, r.event_id
        FROM notification.resend_receipts r
        WHERE r.event_id = p_cursor AND r.delivery_id = p_delivery AND r.tenant_id = p_tenant
    )
    SELECT r.event_id, r.event_type, r.projected_status, r.disposition, r.occurred_at
    FROM notification.resend_receipts r
    JOIN notification.deliveries d ON d.id = r.delivery_id AND d.tenant_id = r.tenant_id
    WHERE p_country = 'IN' AND p_limit BETWEEN 1 AND 51
      AND r.tenant_id = p_tenant AND r.delivery_id = p_delivery AND d.country = 'IN'
      AND d.channel = 'EMAIL' AND d.purpose = 'TRANSACTIONAL' AND d.template_key = 'order-confirmation'
      AND (p_cursor IS NULL OR (r.occurred_at, r.event_id) < (SELECT a.occurred_at, a.event_id FROM anchor a))
    ORDER BY r.occurred_at DESC, r.event_id DESC
    LIMIT CASE WHEN p_limit BETWEEN 1 AND 51 THEN p_limit ELSE 0 END
$$;

REVOKE ALL ON FUNCTION notification.admin_order_email_deliveries(uuid,text,uuid,uuid,text,uuid,integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION notification.admin_order_email_receipts(uuid,text,uuid,text,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION notification.admin_order_email_deliveries(uuid,text,uuid,uuid,text,uuid,integer) TO planext4u_admin_runtime;
GRANT EXECUTE ON FUNCTION notification.admin_order_email_receipts(uuid,text,uuid,text,integer) TO planext4u_admin_runtime;

RESET ROLE;
