package addressretention

// One statement observes one PostgreSQL snapshot after the authority lock
// waits. Each source samples its indexed owner scope before testing the address
// reference. The extra row marks an incomplete inventory. Orders and bookings
// of any status are included, and evidence is checked only by parent record ID.
const inventorySQL = `
WITH target AS MATERIALIZED (
    SELECT id, active, revision FROM commerce.customer_addresses
    WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND id=$4
), checkout_quotes AS MATERIALIZED (
    SELECT q.snapshot #>> '{address,id}' = t.id::text AS matched
    FROM target t, commerce.checkout_quotes q
    WHERE q.tenant_id=$1 AND q.country=$2 AND q.customer_identity_id=$3
    ORDER BY q.created_at DESC LIMIT $5
), checkout_replays AS MATERIALIZED (
    SELECT CASE c.command_type
        WHEN 'QUOTE' THEN c.response_payload #>> '{address,id}' = t.id::text
        WHEN 'PLACE' THEN c.response_payload #>> '{quote,address,id}' = t.id::text
          OR c.response_payload #>> '{order,snapshot,address,address_id}' = t.id::text
        ELSE c.response_payload->>'id' = t.id::text
    END AS matched
    FROM target t, commerce.checkout_commands c
    WHERE c.tenant_id=$1 AND c.country=$2 AND c.customer_identity_id=$3
      AND c.command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE','QUOTE','PLACE')
    ORDER BY c.command_type, c.idempotency_key LIMIT $5
), checkout_intents AS MATERIALIZED (
    SELECT c.authorized_terms #>> '{Quote,address,id}' = t.id::text AS matched
    FROM target t, commerce.checkout_place_intents c
    WHERE c.tenant_id=$1 AND c.country=$2 AND c.customer_identity_id=$3
    ORDER BY c.idempotency_key LIMIT $5
), orders AS MATERIALIZED (
    SELECT o.id, o.checkout_snapshot #>> '{address,address_id}' = t.id::text AS matched
    FROM target t, ordering.orders o
    WHERE o.tenant_id=$1 AND o.country=$2 AND o.customer_identity_id=$3
    ORDER BY o.created_at DESC LIMIT $5
), order_replays AS MATERIALIZED (
    SELECT o.response_payload #>> '{snapshot,address,address_id}' = t.id::text AS matched
    FROM target t, ordering.idempotency_records o
    WHERE o.tenant_id=$1 AND o.country=$2 AND o.customer_identity_id=$3
    ORDER BY o.idempotency_key LIMIT $5
), bookings AS MATERIALIZED (
    SELECT b.id, b.service_address->>'address_id' = t.id::text AS matched
    FROM target t, booking.bookings b
    WHERE b.tenant_id=$1 AND b.country=$2 AND b.customer_identity_id=$3
    ORDER BY b.created_at DESC LIMIT $5
), booking_replays AS MATERIALIZED (
    SELECT b.response_payload #>> '{service_address,address_id}' = t.id::text
        OR b.response_payload #>> '{booking,service_address,address_id}' = t.id::text AS matched
    FROM target t, booking.idempotency_records b
    WHERE b.tenant_id=$1 AND b.country=$2 AND b.subject_id=$3
    ORDER BY b.idempotency_key LIMIT $5
), booking_intents AS MATERIALIZED (
    SELECT b.authorized_terms #>> '{Address,address_id}' = t.id::text
        OR b.authorized_terms #>> '{Request,address_id}' = t.id::text AS matched
    FROM target t, booking.creation_intents b
    WHERE b.tenant_id=$1 AND b.country=$2 AND b.customer_identity_id=$3
    ORDER BY b.idempotency_key LIMIT $5
), observations AS (
    SELECT 'CHECKOUT_QUOTE' AS source, bool_or(matched) AS matched, count(*) AS sampled FROM checkout_quotes
    UNION ALL SELECT 'CHECKOUT_REPLAY', bool_or(matched), count(*) FROM checkout_replays
    UNION ALL SELECT 'CHECKOUT_INTENT', bool_or(matched), count(*) FROM checkout_intents
    UNION ALL SELECT 'ORDER_SNAPSHOT', bool_or(matched), count(*) FROM orders
    UNION ALL SELECT 'ORDER_REPLAY', bool_or(matched), count(*) FROM order_replays
    UNION ALL SELECT 'BOOKING_SNAPSHOT', bool_or(matched), count(*) FROM bookings
    UNION ALL SELECT 'BOOKING_REPLAY', bool_or(matched), count(*) FROM booking_replays
    UNION ALL SELECT 'BOOKING_INTENT', bool_or(matched), count(*) FROM booking_intents
    UNION ALL SELECT 'ORDER_DELIVERY_PROOF', EXISTS (
        SELECT 1 FROM orders o JOIN ordering.delivery_proofs p ON p.order_id=o.id WHERE o.matched
    ), 0
    UNION ALL SELECT 'BOOKING_COMPLETION_EVIDENCE', EXISTS (
        SELECT 1 FROM bookings b JOIN booking.completion_evidence e ON e.booking_id=b.id WHERE b.matched
    ), 0
)
SELECT statement_timestamp(), active, revision,
       ARRAY(SELECT source FROM observations WHERE matched ORDER BY source),
       ARRAY(SELECT source FROM observations WHERE sampled=$5 ORDER BY source)
FROM target`
