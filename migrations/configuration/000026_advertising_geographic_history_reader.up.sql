SET ROLE planext4u_configuration_owner;
CREATE VIEW configuration.advertising_geographic_allocation_lines AS
SELECT a.tenant_id,a.country_code,a.change_id,a.original_change_id,a.revision,c.currency,
       i.source_id,l.postal_code,l.amount_minor
FROM configuration.advertising_geographic_allocations a
JOIN configuration.advertising_cash_receipts c ON c.change_id=a.original_change_id
CROSS JOIN LATERAL jsonb_to_recordset(a.claims->'lines') AS l(postal_code text,amount_minor bigint)
JOIN configuration.advertising_geographic_line_identities i
  ON i.original_change_id=a.original_change_id AND i.postal_code=l.postal_code;
REVOKE ALL ON configuration.advertising_geographic_allocation_lines FROM PUBLIC;
GRANT SELECT ON configuration.advertising_geographic_allocation_lines TO planext4u_admin_runtime;
COMMENT ON VIEW configuration.advertising_geographic_allocation_lines IS
 'Immutable historical postal cash allocations with stable franchise source UUIDs. Does not expose publisher or bank source references.';
RESET ROLE;
