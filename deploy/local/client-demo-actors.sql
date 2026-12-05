-- Synthetic local demonstration fixtures ONLY. Never apply to a shared or live database.
-- These preapproved actors do not establish that bank verification or KYC has run.
BEGIN;
INSERT INTO supply.vendor_applications
    (id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,
     contact_name,bank_reference,bank_holder_name,bank_last4,bank_ifsc,bank_status,
     verified,created_at,updated_at)
VALUES
    ('58e843d2-fc61-41b8-839d-523a49fca5b3','afc1e0db-73cf-40b3-9927-33590133da0b','IN',
     'd5c667ab-3019-48f3-be65-bd742fa7bed2',1,'APPROVED','P4U Demo Market','RETAIL',
     'Demo Vendor','bankref_local_demo_only_001','P4U Demo Market','0000','DEMO0000001',
     'VERIFIED',true,now(),now())
ON CONFLICT (tenant_id,country,vendor_identity_id) DO NOTHING;

INSERT INTO fulfillment.rider_profiles
    (id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,
     vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,
     documents,created_at,updated_at)
VALUES
    ('1116df5f-a5ea-4ba4-b197-d980833a6681','afc1e0db-73cf-40b3-9927-33590133da0b','IN',
     'ce3a325d-3914-4d32-99cd-617e508e2171',1,'APPROVED','P4U Demo Rider','***0000',
     'MOTORBIKE','DEMO001','bankref_local_rider_demo_001','VERIFIED',ARRAY['600001'],
     2,'[]',now(),now())
ON CONFLICT (tenant_id,country,rider_identity_id) DO NOTHING;
COMMIT;
